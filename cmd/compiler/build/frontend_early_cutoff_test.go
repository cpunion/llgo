// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
)

type earlyCutoffTraceStats struct {
	ssa     map[string]bool
	lowered map[string]bool
	codegen map[string]bool
}

func parseEarlyCutoffTrace(t *testing.T, tracePath string) earlyCutoffTraceStats {
	t.Helper()
	raw, err := os.ReadFile(tracePath)
	if err != nil {
		t.Fatal(err)
	}
	var events []buildTraceEvent
	if err := json.Unmarshal(raw, &events); err != nil {
		t.Fatal(err)
	}
	stats := earlyCutoffTraceStats{
		ssa:     make(map[string]bool),
		lowered: make(map[string]bool),
		codegen: make(map[string]bool),
	}
	for _, ev := range events {
		if ev.Args == nil {
			continue
		}
		pkgID, _ := ev.Args["package_id"].(string)
		if pkgID == "" {
			continue
		}
		switch ev.Args["stage"] {
		case "ssa":
			stats.ssa[pkgID] = true
		case "backend+publish":
			if v, ok := ev.Args["llvm_module_prepared"].(bool); ok && v {
				stats.lowered[pkgID] = true
			}
			if v, ok := ev.Args["llvm_codegen_started"].(bool); ok && v {
				stats.codegen[pkgID] = true
			}
		}
	}
	return stats
}

func copyDirRecursive(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return os.WriteFile(target, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestExportContractEarlyCutoffContractUnchanged(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")

	dir := writeMultiBuildModule(t, map[string]string{
		"biz/biz.go": "",
		"mid/mid.go": `package mid
import "example.com/multibuild/biz"
//go:noinline
func Run(disable bool) int {
	biz.SetDisableRecover(disable)
	if biz.RecoverEnabled() {
		return biz.StatusCode() + 10
	}
	return biz.StatusCode()
}
`,
		"top/top.go": `package top
import "example.com/multibuild/mid"
//go:noinline
func Entry() int {
	return mid.Run(false) + mid.Run(true)
}
`,
		"bystander/bystander.go": `package bystander
import "example.com/multibuild/biz"
//go:noinline
func Check() int {
	return biz.StatusCode()
}
`,
		"main.go": `package main
import (
	"example.com/multibuild/bystander"
	"example.com/multibuild/top"
)
func main() {
	println(top.Entry(), bystander.Check())
}
`,
	})

	bizBase := `package biz

var enableRecover = true

//go:noinline
func SetDisableRecover(disableRecover bool) {
	enableRecover = !disableRecover
}

//go:noinline
func RecoverEnabled() bool {
	return enableRecover
}

//go:noinline
func StatusCode() int {
	type localWrap struct{ v int }
	w := localWrap{v: 100}
	return w.v
}
`
	writeFile(t, filepath.Join(dir, "biz", "biz.go"), bizBase)

	buildWithCache := func(cacheDir string, force bool) (string, earlyCutoffTraceStats) {
		t.Helper()
		oldRoot := cacheRootFunc
		cacheRootFunc = func() string { return cacheDir }
		defer func() { cacheRootFunc = oldRoot }()

		cfg := NewDefaultConf(ModeBuild)
		cfg.OptLevel = optlevel.O0
		cfg.ForceRebuild = force
		cfg.OutFile = filepath.Join(t.TempDir(), "probe"+defaultAppExt(cfg))
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		out := runEarlyCutoffBin(t, cfg.OutFile)
		return out, parseEarlyCutoffTrace(t, cfg.BuildTrace)
	}

	// Warm up a clean unedited cache snapshot (cold + warm).
	snapCache := t.TempDir()
	coldOut, coldStats := buildWithCache(snapCache, false)
	if coldOut != "210 100" {
		t.Fatalf("cold output = %q, want %q", coldOut, "210 100")
	}
	if !coldStats.ssa["example.com/multibuild/biz"] || !coldStats.ssa["example.com/multibuild/mid"] || !coldStats.ssa["example.com/multibuild/top"] {
		t.Fatalf("cold build did not build expected packages: %+v", coldStats.ssa)
	}
	warmOut, _ := buildWithCache(snapCache, false)
	if warmOut != "210 100" {
		t.Fatalf("warm output = %q, want %q", warmOut, "210 100")
	}

	assertDownstreamSkipped := func(phase string, stats earlyCutoffTraceStats) {
		t.Helper()
		if !stats.ssa["example.com/multibuild/biz"] || !stats.codegen["example.com/multibuild/biz"] {
			t.Fatalf("%s: edited pkg biz must rebuild SSA & codegen (ssa=%v codegen=%v)",
				phase, stats.ssa["example.com/multibuild/biz"], stats.codegen["example.com/multibuild/biz"])
		}
		for _, dep := range []string{
			"example.com/multibuild/mid",
			"example.com/multibuild/top",
			"example.com/multibuild/bystander",
		} {
			if stats.ssa[dep] || stats.lowered[dep] || stats.codegen[dep] {
				t.Fatalf("%s: downstream %s was not cut off: ssa=%v lowered=%v codegen=%v",
					phase, dep, stats.ssa[dep], stats.lowered[dep], stats.codegen[dep])
			}
		}
	}

	// 1. First edit (_ = 42 control) from a fresh copy of the unedited snapshot.
	noopCache := t.TempDir()
	copyDirRecursive(t, snapCache, noopCache)
	bizNoop := strings.Replace(bizBase,
		"enableRecover = !disableRecover",
		"_ = 42\n\tenableRecover = !disableRecover", 1)
	writeFile(t, filepath.Join(dir, "biz", "biz.go"), bizNoop)
	gotNoop, statsNoop := buildWithCache(noopCache, false)
	refNoop, _ := buildWithCache(t.TempDir(), true)
	if gotNoop != refNoop || gotNoop != "210 100" {
		t.Fatalf("first_edit_noop output=%q force=%q want=210 100", gotNoop, refNoop)
	}
	assertDownstreamSkipped("first_edit_noop", statsNoop)

	// 2. First edit (observable behavior change, contract unchanged) from a fresh snapshot copy.
	behaviorCache := t.TempDir()
	copyDirRecursive(t, snapCache, behaviorCache)
	bizBehavior1 := strings.Replace(bizBase,
		"enableRecover = !disableRecover",
		"if disableRecover {\n\t\tenableRecover = true\n\t\treturn\n\t}\n\tenableRecover = true", 1)
	writeFile(t, filepath.Join(dir, "biz", "biz.go"), bizBehavior1)
	gotB1, statsB1 := buildWithCache(behaviorCache, false)
	refB1, _ := buildWithCache(t.TempDir(), true)
	if gotB1 != refB1 || gotB1 != "220 100" {
		t.Fatalf("first_edit_behavior output=%q force=%q want=220 100", gotB1, refB1)
	}
	assertDownstreamSkipped("first_edit_behavior", statsB1)

	// 3. Subsequent behavior-changing edit in behaviorCache (changes StatusCode value too).
	bizBehavior2 := strings.Replace(bizBehavior1, "w := localWrap{v: 100}", "w := localWrap{v: 150}", 1)
	writeFile(t, filepath.Join(dir, "biz", "biz.go"), bizBehavior2)
	gotB2, statsB2 := buildWithCache(behaviorCache, false)
	refB2, _ := buildWithCache(t.TempDir(), true)
	if gotB2 != refB2 || gotB2 != "320 150" {
		t.Fatalf("subsequent_edit_behavior output=%q force=%q want=320 150", gotB2, refB2)
	}
	assertDownstreamSkipped("subsequent_edit_behavior", statsB2)
}

func TestExportContractEarlyCutoffContractChanged(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv(llgoBuildCache, "1")
	t.Setenv(llgoEscapeCache, "1")

	dir := writeMultiBuildModule(t, map[string]string{
		"biz/biz.go": "",
		"inlconsumer/inlconsumer.go": `package inlconsumer
import "example.com/multibuild/biz"
//go:noinline
func Run(x int) int { return biz.InlineOp(x) }
`,
		"escconsumer/escconsumer.go": `package escconsumer
import "example.com/multibuild/biz"
//go:noinline
func Run(x int) int {
	var b biz.Box
	b.V = x
	return biz.Borrow(&b)
}
`,
		"ptrconsumer/ptrconsumer.go": `package ptrconsumer
import "example.com/multibuild/biz"
//go:noinline
func Run(x int) int {
	var b biz.Box
	b.V = x
	return b.Read()
}
`,
		"fnvalconsumer/fnvalconsumer.go": `package fnvalconsumer
import "example.com/multibuild/biz"
//go:noinline
func Run(x int) int {
	var b biz.Box
	b.V = x
	fn := biz.Borrow
	return fn(&b)
}
`,
		"bystander/bystander.go": `package bystander
import "example.com/multibuild/biz"
//go:noinline
func Run(x int) int { return biz.Other(x) }
`,
		"main.go": `package main
import (
	"example.com/multibuild/bystander"
	"example.com/multibuild/escconsumer"
	"example.com/multibuild/fnvalconsumer"
	"example.com/multibuild/inlconsumer"
	"example.com/multibuild/ptrconsumer"
)
func main() {
	println(inlconsumer.Run(5), escconsumer.Run(6), ptrconsumer.Run(7), fnvalconsumer.Run(8), bystander.Run(9))
}
`,
	})

	bizSource := func(inlineDelta int, borrowEscapes, readEscapes bool, otherDelta int) string {
		borrowBody := "return p.V"
		if borrowEscapes {
			borrowBody = "Sink = p\n\treturn p.V + 100"
		}
		readBody := "return b.V"
		if readEscapes {
			readBody = "Sink = b\n\treturn b.V + 200"
		}
		return fmt.Sprintf(`package biz

type Box struct {
	V int
	P [8]int
}

var Bias = 3
var Sink *Box

func InlineOp(x int) int {
	return x + Bias + %d
}

//go:noinline
func Borrow(p *Box) int {
	%s
}

//go:noinline
func (b *Box) Read() int {
	%s
}

//go:noinline
func Other(x int) int {
	return x + %d
}
`, inlineDelta, borrowBody, readBody, otherDelta)
	}

	warmCache := t.TempDir()
	runBuild := func(cacheDir string, force bool) (string, earlyCutoffTraceStats) {
		t.Helper()
		oldRoot := cacheRootFunc
		cacheRootFunc = func() string { return cacheDir }
		defer func() { cacheRootFunc = oldRoot }()

		cfg := NewDefaultConf(ModeBuild)
		cfg.OptLevel = optlevel.Os
		cfg.ForceRebuild = force
		cfg.OutFile = filepath.Join(t.TempDir(), "probe"+defaultAppExt(cfg))
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		return runEarlyCutoffBin(t, cfg.OutFile), parseEarlyCutoffTrace(t, cfg.BuildTrace)
	}

	checkPhase := func(name, src, wantOut string, wantRebuild map[string]bool) {
		t.Helper()
		writeFile(t, filepath.Join(dir, "biz", "biz.go"), src)
		got, stats := runBuild(warmCache, false)
		ref, _ := runBuild(t.TempDir(), true)
		if got != ref || got != wantOut {
			t.Fatalf("%s: output=%q force=%q want=%q", name, got, ref, wantOut)
		}
		for short, want := range wantRebuild {
			pkgID := "example.com/multibuild/" + short
			if stats.ssa[pkgID] != want {
				t.Errorf("%s: pkg %s SSA=%v, want %v (lowered=%v codegen=%v)",
					name, short, stats.ssa[pkgID], want, stats.lowered[pkgID], stats.codegen[pkgID])
			}
			if !want && (stats.lowered[pkgID] || stats.codegen[pkgID]) {
				t.Errorf("%s: pkg %s expected skip but lowered=%v codegen=%v",
					name, short, stats.lowered[pkgID], stats.codegen[pkgID])
			}
		}
	}

	// 0. Cold build: all packages build.
	checkPhase("cold", bizSource(1, false, false, 1), "9 6 7 8 10", map[string]bool{
		"biz": true, "inlconsumer": true, "escconsumer": true,
		"ptrconsumer": true, "fnvalconsumer": true, "bystander": true,
	})

	// 1. Under -Os, modify inlined body of non-scalar InlineOp: ONLY biz + inlconsumer rebuild;
	// escconsumer, ptrconsumer, fnvalconsumer, and bystander MUST all skip SSA/LLVM.
	checkPhase("inline_body_changed", bizSource(10, false, false, 1), "18 6 7 8 10", map[string]bool{
		"biz": true, "inlconsumer": true, "escconsumer": false,
		"ptrconsumer": false, "fnvalconsumer": false, "bystander": false,
	})

	// 2. Change escape summary of Borrow (stack -> heap): biz + escconsumer + fnvalconsumer rebuild
	// (inlconsumer conservatively rebuilds under -Os because it inlines non-scalar InlineOp from biz);
	// ptrconsumer and bystander MUST still skip SSA/LLVM.
	checkPhase("escape_summary_changed", bizSource(10, true, false, 1), "18 106 7 108 10", map[string]bool{
		"biz": true, "inlconsumer": true, "escconsumer": true,
		"ptrconsumer": false, "fnvalconsumer": true, "bystander": false,
	})

	// 3. Change escape summary of pointer-receiver method (*Box).Read: biz + ptrconsumer rebuild
	// (inlconsumer conservatively rebuilds under -Os);
	// escconsumer, fnvalconsumer, and bystander MUST still skip SSA/LLVM.
	checkPhase("ptr_method_escape_changed", bizSource(10, true, true, 1), "18 106 207 108 10", map[string]bool{
		"biz": true, "inlconsumer": true, "escconsumer": false,
		"ptrconsumer": true, "fnvalconsumer": false, "bystander": false,
	})

	// 4. Contract-unchanged behavior edit in //go:noinline Other: biz rebuilds
	// (inlconsumer conservatively rebuilds under -Os);
	// every non-inline consumer (escconsumer, ptrconsumer, fnvalconsumer, bystander) skips SSA/LLVM
	// while runtime output reflects +50.
	checkPhase("noinline_behavior_unchanged_contract", bizSource(10, true, true, 50), "18 106 207 108 59", map[string]bool{
		"biz": true, "inlconsumer": true, "escconsumer": false,
		"ptrconsumer": false, "fnvalconsumer": false, "bystander": false,
	})
}

func TestExportContractEarlyCutoffLongStringInline(t *testing.T) {
	t.Setenv(llgoBuildCache, "1")
	t.Setenv("LLGO_DEV_INCREMENTAL", "0")

	dir := t.TempDir()
	for _, sub := range []string{"leaf", "consumer", "bystander"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/multibuild\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "consumer", "consumer.go"), `package consumer

import "example.com/multibuild/leaf"

//go:noinline
func Tag() string {
	return leaf.LongTag()
}
`)
	writeFile(t, filepath.Join(dir, "bystander", "bystander.go"), `package bystander

import "example.com/multibuild/leaf"

//go:noinline
func Keep() int {
	return leaf.Other()
}
`)
	writeFile(t, filepath.Join(dir, "main.go"), `package main

import (
	"example.com/multibuild/bystander"
	"example.com/multibuild/consumer"
)

func main() {
	println(consumer.Tag(), bystander.Keep())
}
`)

	leafSrc := func(suffix string) string {
		return fmt.Sprintf(`package leaf

func LongTag() string {
	return "012345678901234567890-prefix-%s"
}

//go:noinline
func Other() int {
	return 7
}
`, suffix)
	}

	warmCache := t.TempDir()
	runBuild := func(cacheDir string, force bool) (string, earlyCutoffTraceStats) {
		t.Helper()
		oldRoot := cacheRootFunc
		cacheRootFunc = func() string { return cacheDir }
		defer func() { cacheRootFunc = oldRoot }()

		cfg := NewDefaultConf(ModeBuild)
		cfg.OptLevel = optlevel.Os
		cfg.ForceRebuild = force
		cfg.OutFile = filepath.Join(t.TempDir(), "probe"+defaultAppExt(cfg))
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		return runEarlyCutoffBin(t, cfg.OutFile), parseEarlyCutoffTrace(t, cfg.BuildTrace)
	}

	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc("OLD"))
	got1, _ := runBuild(warmCache, false)
	if got1 != "012345678901234567890-prefix-OLD 7" {
		t.Fatalf("cold output=%q", got1)
	}

	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc("NEW"))
	got2, stats2 := runBuild(warmCache, false)
	ref2, _ := runBuild(t.TempDir(), true)
	if got2 != ref2 || got2 != "012345678901234567890-prefix-NEW 7" {
		t.Fatalf("long string tail edit: warm=%q force=%q", got2, ref2)
	}
	if !stats2.ssa["example.com/multibuild/consumer"] || !stats2.codegen["example.com/multibuild/consumer"] {
		t.Fatalf("expected consumer rebuild on long string tail edit: ssa=%v codegen=%v",
			stats2.ssa["example.com/multibuild/consumer"], stats2.codegen["example.com/multibuild/consumer"])
	}
	if stats2.ssa["example.com/multibuild/bystander"] || stats2.codegen["example.com/multibuild/bystander"] {
		t.Fatalf("expected bystander skip on long string tail edit: ssa=%v codegen=%v",
			stats2.ssa["example.com/multibuild/bystander"], stats2.codegen["example.com/multibuild/bystander"])
	}
}

func TestExportContractEarlyCutoffUnexportedTypeExportedMethod(t *testing.T) {
	t.Setenv(llgoBuildCache, "1")
	t.Setenv("LLGO_DEV_INCREMENTAL", "0")

	dir := t.TempDir()
	for _, sub := range []string{"leaf", "valconsumer", "ptrconsumer", "bystander"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/multibuild\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "valconsumer", "valconsumer.go"), `package valconsumer

import "example.com/multibuild/leaf"

//go:noinline
func Read() int {
	return leaf.New().Value()
}
`)
	writeFile(t, filepath.Join(dir, "ptrconsumer", "ptrconsumer.go"), `package ptrconsumer

import "example.com/multibuild/leaf"

//go:noinline
func Read() int {
	return leaf.NewPtr().PtrValue()
}
`)
	writeFile(t, filepath.Join(dir, "bystander", "bystander.go"), `package bystander

import "example.com/multibuild/leaf"

//go:noinline
func Keep() int {
	return leaf.Other()
}
`)
	writeFile(t, filepath.Join(dir, "main.go"), `package main

import (
	"example.com/multibuild/bystander"
	"example.com/multibuild/ptrconsumer"
	"example.com/multibuild/valconsumer"
)

func main() {
	println(valconsumer.Read(), ptrconsumer.Read(), bystander.Keep())
}
`)

	leafSrc := func(valRet, ptrRet int) string {
		return fmt.Sprintf(`package leaf

type hidden struct{ base int }

//go:noinline
func New() hidden { return hidden{base: 0} }

func (h hidden) Value() int { return h.base + %d }

type hiddenPtr struct{ base int }

//go:noinline
func NewPtr() *hiddenPtr { return &hiddenPtr{base: 0} }

func (h *hiddenPtr) PtrValue() int { return h.base + %d }

//go:noinline
func Other() int { return 9 }
`, valRet, ptrRet)
	}

	warmCache := t.TempDir()
	runBuild := func(cacheDir string, force bool) (string, earlyCutoffTraceStats) {
		t.Helper()
		oldRoot := cacheRootFunc
		cacheRootFunc = func() string { return cacheDir }
		defer func() { cacheRootFunc = oldRoot }()

		cfg := NewDefaultConf(ModeBuild)
		cfg.OptLevel = optlevel.Os
		cfg.ForceRebuild = force
		cfg.OutFile = filepath.Join(t.TempDir(), "probe"+defaultAppExt(cfg))
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		return runEarlyCutoffBin(t, cfg.OutFile), parseEarlyCutoffTrace(t, cfg.BuildTrace)
	}

	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc(41, 10))
	got0, _ := runBuild(warmCache, false)
	if got0 != "41 10 9" {
		t.Fatalf("cold output=%q", got0)
	}

	// Edit exported value-receiver method on unexported type: valconsumer rebuilds; bystander skips.
	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc(42, 10))
	got1, stats1 := runBuild(warmCache, false)
	ref1, _ := runBuild(t.TempDir(), true)
	if got1 != ref1 || got1 != "42 10 9" {
		t.Fatalf("unexported value-method edit: warm=%q force=%q", got1, ref1)
	}
	if !stats1.ssa["example.com/multibuild/valconsumer"] || !stats1.codegen["example.com/multibuild/valconsumer"] {
		t.Fatalf("expected valconsumer rebuild: ssa=%v codegen=%v",
			stats1.ssa["example.com/multibuild/valconsumer"], stats1.codegen["example.com/multibuild/valconsumer"])
	}
	if stats1.ssa["example.com/multibuild/bystander"] || stats1.codegen["example.com/multibuild/bystander"] {
		t.Fatalf("expected bystander skip: ssa=%v codegen=%v",
			stats1.ssa["example.com/multibuild/bystander"], stats1.codegen["example.com/multibuild/bystander"])
	}

	// Edit exported pointer-receiver method on unexported type: ptrconsumer rebuilds; bystander skips.
	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc(42, 20))
	got2, stats2 := runBuild(warmCache, false)
	ref2, _ := runBuild(t.TempDir(), true)
	if got2 != ref2 || got2 != "42 20 9" {
		t.Fatalf("unexported ptr-method edit: warm=%q force=%q", got2, ref2)
	}
	if !stats2.ssa["example.com/multibuild/ptrconsumer"] || !stats2.codegen["example.com/multibuild/ptrconsumer"] {
		t.Fatalf("expected ptrconsumer rebuild: ssa=%v codegen=%v",
			stats2.ssa["example.com/multibuild/ptrconsumer"], stats2.codegen["example.com/multibuild/ptrconsumer"])
	}
	if stats2.ssa["example.com/multibuild/bystander"] || stats2.codegen["example.com/multibuild/bystander"] {
		t.Fatalf("expected bystander skip: ssa=%v codegen=%v",
			stats2.ssa["example.com/multibuild/bystander"], stats2.codegen["example.com/multibuild/bystander"])
	}
}

func TestExportContractEarlyCutoffGenericImportRebind(t *testing.T) {
	t.Setenv(llgoBuildCache, "1")
	t.Setenv("LLGO_DEV_INCREMENTAL", "1")

	dir := t.TempDir()
	for _, sub := range []string{"left", "right", "leaf", "consumer"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/multibuild\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "left", "left.go"), "package left\n\nconst Code = 41\n")
	writeFile(t, filepath.Join(dir, "right", "right.go"), "package right\n\nconst Code = 42\n")
	writeFile(t, filepath.Join(dir, "consumer", "consumer.go"), `package consumer

import "example.com/multibuild/leaf"

//go:noinline
func Run() int {
	return leaf.Value[int](1)
}
`)
	writeFile(t, filepath.Join(dir, "main.go"), `package main

import "example.com/multibuild/consumer"

func main() {
	println(consumer.Run())
}
`)

	leafSrc := func(targetPkg, unusedPkg string, localBias int) string {
		return fmt.Sprintf(`package leaf

import (
	target "example.com/multibuild/%s"
	_ "example.com/multibuild/%s"
)

const localBias = %d

func Value[T any](v T) int {
	_ = v
	return target.Code + localBias
}
`, targetPkg, unusedPkg, localBias)
	}

	warmCache := t.TempDir()
	runBuild := func(cacheDir string, force bool) (string, earlyCutoffTraceStats) {
		t.Helper()
		oldRoot := cacheRootFunc
		cacheRootFunc = func() string { return cacheDir }
		defer func() { cacheRootFunc = oldRoot }()

		cfg := NewDefaultConf(ModeBuild)
		cfg.OptLevel = optlevel.O0
		cfg.ForceRebuild = force
		cfg.OutFile = filepath.Join(t.TempDir(), "probe"+defaultAppExt(cfg))
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		return runEarlyCutoffBin(t, cfg.OutFile), parseEarlyCutoffTrace(t, cfg.BuildTrace)
	}

	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc("left", "right", 0))
	got0, _ := runBuild(warmCache, false)
	if got0 != "41" {
		t.Fatalf("cold output=%q", got0)
	}

	// Rebind import alias target from left to right without changing Value[T]'s text or leaf's package graph.
	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc("right", "left", 0))
	got1, stats1 := runBuild(warmCache, false)
	ref1, _ := runBuild(t.TempDir(), true)
	if got1 != ref1 || got1 != "42" {
		t.Fatalf("generic import rebind: warm=%q force=%q", got1, ref1)
	}
	if !stats1.ssa["example.com/multibuild/consumer"] || !stats1.codegen["example.com/multibuild/consumer"] {
		t.Fatalf("expected consumer rebuild on generic import rebind: ssa=%v codegen=%v",
			stats1.ssa["example.com/multibuild/consumer"], stats1.codegen["example.com/multibuild/consumer"])
	}

	// Also change unexported package constant referenced by Value[T] without changing Value[T]'s text.
	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc("right", "left", 100))
	got2, stats2 := runBuild(warmCache, false)
	ref2, _ := runBuild(t.TempDir(), true)
	if got2 != ref2 || got2 != "142" {
		t.Fatalf("generic unexported const edit: warm=%q force=%q", got2, ref2)
	}
	if !stats2.ssa["example.com/multibuild/consumer"] || !stats2.codegen["example.com/multibuild/consumer"] {
		t.Fatalf("expected consumer rebuild on generic unexported const edit: ssa=%v codegen=%v",
			stats2.ssa["example.com/multibuild/consumer"], stats2.codegen["example.com/multibuild/consumer"])
	}
}

func TestExportContractEarlyCutoffParamTempNameCollision(t *testing.T) {
	t.Setenv(llgoBuildCache, "1")
	t.Setenv("LLGO_DEV_INCREMENTAL", "0")

	dir := t.TempDir()
	for _, sub := range []string{"leaf", "consumer", "bystander"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/multibuild\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "consumer", "consumer.go"), `package consumer

import "example.com/multibuild/leaf"

//go:noinline
func Run(x int) int {
	return leaf.Sub(x)
}
`)
	writeFile(t, filepath.Join(dir, "bystander", "bystander.go"), `package bystander

import "example.com/multibuild/leaf"

//go:noinline
func Keep() int {
	return leaf.Other()
}
`)
	writeFile(t, filepath.Join(dir, "main.go"), `package main

import (
	"example.com/multibuild/bystander"
	"example.com/multibuild/consumer"
)

func main() {
	println(consumer.Run(5), bystander.Keep())
}
`)

	leafSrc := func(retExpr string) string {
		return fmt.Sprintf(`package leaf

func Sub(t0 int) int {
	a := t0 + 10
	return %s
}

//go:noinline
func Other() int {
	return 3
}
`, retExpr)
	}

	warmCache := t.TempDir()
	runBuild := func(cacheDir string, force bool) (string, earlyCutoffTraceStats) {
		t.Helper()
		oldRoot := cacheRootFunc
		cacheRootFunc = func() string { return cacheDir }
		defer func() { cacheRootFunc = oldRoot }()

		cfg := NewDefaultConf(ModeBuild)
		cfg.OptLevel = optlevel.Os
		cfg.ForceRebuild = force
		cfg.OutFile = filepath.Join(t.TempDir(), "probe"+defaultAppExt(cfg))
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		return runEarlyCutoffBin(t, cfg.OutFile), parseEarlyCutoffTrace(t, cfg.BuildTrace)
	}

	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc("t0 - a"))
	got0, _ := runBuild(warmCache, false)
	if got0 != "-10 3" {
		t.Fatalf("cold output=%q", got0)
	}

	// Swap operands where Go param and first SSA temp are both named "t0" of type int.
	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc("a - t0"))
	got1, stats1 := runBuild(warmCache, false)
	ref1, _ := runBuild(t.TempDir(), true)
	if got1 != ref1 || got1 != "10 3" {
		t.Fatalf("param/temp t0 collision edit: warm=%q force=%q", got1, ref1)
	}
	if !stats1.ssa["example.com/multibuild/consumer"] || !stats1.codegen["example.com/multibuild/consumer"] {
		t.Fatalf("expected consumer rebuild on operand swap: ssa=%v codegen=%v",
			stats1.ssa["example.com/multibuild/consumer"], stats1.codegen["example.com/multibuild/consumer"])
	}
	if stats1.ssa["example.com/multibuild/bystander"] || stats1.codegen["example.com/multibuild/bystander"] {
		t.Fatalf("expected bystander skip on operand swap: ssa=%v codegen=%v",
			stats1.ssa["example.com/multibuild/bystander"], stats1.codegen["example.com/multibuild/bystander"])
	}
}

func TestExportContractEarlyCutoffLocalNamedTypeUnderlying(t *testing.T) {
	t.Setenv(llgoBuildCache, "1")
	t.Setenv("LLGO_DEV_INCREMENTAL", "0")

	dir := t.TempDir()
	for _, sub := range []string{"leaf", "localconsumer", "pkgconsumer", "bystander"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/multibuild\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "localconsumer", "localconsumer.go"), `package localconsumer

import "example.com/multibuild/leaf"

//go:noinline
func Run(x int) int {
	return leaf.Value(x)
}
`)
	writeFile(t, filepath.Join(dir, "pkgconsumer", "pkgconsumer.go"), `package pkgconsumer

import "example.com/multibuild/leaf"

//go:noinline
func Run(x int) int {
	return leaf.PkgValue(x)
}
`)
	writeFile(t, filepath.Join(dir, "bystander", "bystander.go"), `package bystander

import "example.com/multibuild/leaf"

//go:noinline
func Keep() int {
	return leaf.Other()
}
`)
	writeFile(t, filepath.Join(dir, "main.go"), `package main

import (
	"example.com/multibuild/bystander"
	"example.com/multibuild/localconsumer"
	"example.com/multibuild/pkgconsumer"
)

func main() {
	println(localconsumer.Run(257), pkgconsumer.Run(257), bystander.Keep())
}
`)

	leafSrc := func(localUnder, pkgUnder string) string {
		return fmt.Sprintf(`package leaf

type pkgWord %s

func Value(x int) int {
	type word %s
	return int(word(x))
}

func PkgValue(x int) int {
	return int(pkgWord(x))
}

//go:noinline
func Other() int {
	return 11
}
`, pkgUnder, localUnder)
	}

	warmCache := t.TempDir()
	runBuild := func(cacheDir string, force bool) (string, earlyCutoffTraceStats) {
		t.Helper()
		oldRoot := cacheRootFunc
		cacheRootFunc = func() string { return cacheDir }
		defer func() { cacheRootFunc = oldRoot }()

		cfg := NewDefaultConf(ModeBuild)
		cfg.OptLevel = optlevel.Os
		cfg.ForceRebuild = force
		cfg.OutFile = filepath.Join(t.TempDir(), "probe"+defaultAppExt(cfg))
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		return runEarlyCutoffBin(t, cfg.OutFile), parseEarlyCutoffTrace(t, cfg.BuildTrace)
	}

	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc("int8", "int8"))
	got0, _ := runBuild(warmCache, false)
	if got0 != "1 1 11" {
		t.Fatalf("cold output=%q", got0)
	}

	// Change function-local named type underlying int8 -> int16: localconsumer rebuilds; bystander skips.
	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc("int16", "int8"))
	got1, stats1 := runBuild(warmCache, false)
	ref1, _ := runBuild(t.TempDir(), true)
	if got1 != ref1 || got1 != "257 1 11" {
		t.Fatalf("local named type edit: warm=%q force=%q", got1, ref1)
	}
	if !stats1.ssa["example.com/multibuild/localconsumer"] || !stats1.codegen["example.com/multibuild/localconsumer"] {
		t.Fatalf("expected localconsumer rebuild: ssa=%v codegen=%v",
			stats1.ssa["example.com/multibuild/localconsumer"], stats1.codegen["example.com/multibuild/localconsumer"])
	}
	if stats1.ssa["example.com/multibuild/bystander"] || stats1.codegen["example.com/multibuild/bystander"] {
		t.Fatalf("expected bystander skip: ssa=%v codegen=%v",
			stats1.ssa["example.com/multibuild/bystander"], stats1.codegen["example.com/multibuild/bystander"])
	}

	// Change unexported package-level named type underlying int8 -> int16: pkgconsumer MUST rebuild
	// and match -a (exportdata includes package-level named types, so all importers may conservatively rebuild).
	writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), leafSrc("int16", "int16"))
	got2, stats2 := runBuild(warmCache, false)
	ref2, _ := runBuild(t.TempDir(), true)
	if got2 != ref2 || got2 != "257 257 11" {
		t.Fatalf("pkg unexported named type edit: warm=%q force=%q", got2, ref2)
	}
	if !stats2.ssa["example.com/multibuild/pkgconsumer"] || !stats2.codegen["example.com/multibuild/pkgconsumer"] {
		t.Fatalf("expected pkgconsumer rebuild: ssa=%v codegen=%v",
			stats2.ssa["example.com/multibuild/pkgconsumer"], stats2.codegen["example.com/multibuild/pkgconsumer"])
	}
}

func TestExportContractEarlyCutoffDevIncrementalWithOs(t *testing.T) {
	t.Setenv(llgoBuildCache, "1")
	t.Setenv("LLGO_DEV_INCREMENTAL", "1")

	dir := t.TempDir()
	for _, sub := range []string{"leaf", "subconsumer", "wordconsumer", "helperconsumer", "bystander"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeFile(t, filepath.Join(dir, "go.mod"), "module example.com/multibuild\n\ngo 1.24\n")
	writeFile(t, filepath.Join(dir, "subconsumer", "subconsumer.go"), `package subconsumer

import "example.com/multibuild/leaf"

//go:noinline
func Run(x int) int { return leaf.Sub(x) }
`)
	writeFile(t, filepath.Join(dir, "wordconsumer", "wordconsumer.go"), `package wordconsumer

import "example.com/multibuild/leaf"

//go:noinline
func Run(x int) int { return leaf.Trunc(x) }
`)
	writeFile(t, filepath.Join(dir, "helperconsumer", "helperconsumer.go"), `package helperconsumer

import "example.com/multibuild/leaf"

//go:noinline
func Run(x int) int { return leaf.ViaHelper(x) }
`)
	writeFile(t, filepath.Join(dir, "bystander", "bystander.go"), `package bystander

import "example.com/multibuild/leaf"

//go:noinline
func Keep() int { return leaf.Other() }
`)
	writeFile(t, filepath.Join(dir, "main.go"), `package main

import (
	"example.com/multibuild/bystander"
	"example.com/multibuild/helperconsumer"
	"example.com/multibuild/subconsumer"
	"example.com/multibuild/wordconsumer"
)

func main() {
	println(subconsumer.Run(5), wordconsumer.Run(257), helperconsumer.Run(3), bystander.Keep())
}
`)

	leafSrc := func(subExpr, wordType, helperCall string) string {
		return fmt.Sprintf(`package leaf

func Sub(t0 int) int {
	a := t0 + 10
	return %s
}

func Trunc(x int) int {
	type word %s
	return int(word(x))
}

func helperA(x int) int { return x + 10 }
func helperB(x int) int { return x + 20 }

func ViaHelper(x int) int {
	return %s(x)
}

//go:noinline
func Other() int { return 9 }
`, subExpr, wordType, helperCall)
	}

	warmCache := t.TempDir()
	runBuild := func(cacheDir string, force bool) (string, earlyCutoffTraceStats) {
		t.Helper()
		oldRoot := cacheRootFunc
		cacheRootFunc = func() string { return cacheDir }
		defer func() { cacheRootFunc = oldRoot }()

		cfg := NewDefaultConf(ModeBuild)
		cfg.OptLevel = optlevel.Os
		cfg.ForceRebuild = force
		cfg.OutFile = filepath.Join(t.TempDir(), "probe"+defaultAppExt(cfg))
		cfg.BuildTrace = filepath.Join(t.TempDir(), "trace.json")
		if _, err := Build(Invocation{Args: []string{"."}, Dir: dir, Config: cfg}); err != nil {
			t.Fatal(err)
		}
		return runEarlyCutoffBin(t, cfg.OutFile), parseEarlyCutoffTrace(t, cfg.BuildTrace)
	}

	check := func(name, src, want, mustRebuild string) {
		t.Helper()
		writeFile(t, filepath.Join(dir, "leaf", "leaf.go"), src)
		got, stats := runBuild(warmCache, false)
		ref, _ := runBuild(t.TempDir(), true)
		if got != ref || got != want {
			t.Fatalf("%s: warm=%q force=%q want=%q", name, got, ref, want)
		}
		if mustRebuild != "" {
			pkgID := "example.com/multibuild/" + mustRebuild
			if !stats.ssa[pkgID] || !stats.codegen[pkgID] {
				t.Fatalf("%s: expected %s rebuild: ssa=%v codegen=%v", name, mustRebuild, stats.ssa[pkgID], stats.codegen[pkgID])
			}
			if stats.ssa["example.com/multibuild/bystander"] || stats.codegen["example.com/multibuild/bystander"] {
				t.Fatalf("%s: expected bystander skip: ssa=%v codegen=%v",
					name, stats.ssa["example.com/multibuild/bystander"], stats.codegen["example.com/multibuild/bystander"])
			}
		}
	}

	// 0. Cold build under -Os + LLGO_DEV_INCREMENTAL=1.
	check("cold", leafSrc("t0 - a", "int8", "helperA"), "-10 1 13 9", "")
	// 1. Operand swap with param/temp name collision (t0).
	check("operand_swap", leafSrc("a - t0", "int8", "helperA"), "10 1 13 9", "subconsumer")
	// 2. Local named type width change (int8 -> int16).
	check("local_type_width", leafSrc("a - t0", "int16", "helperA"), "10 257 13 9", "wordconsumer")
	// 3. Called unexported helper switch (helperA -> helperB).
	check("helper_switch", leafSrc("a - t0", "int16", "helperB"), "10 257 23 9", "helperconsumer")
}

func runEarlyCutoffBin(t *testing.T, bin string) string {
	t.Helper()
	out, err := exec.Command(bin).CombinedOutput()
	if err != nil {
		t.Fatalf("run %s: %v\n%s", bin, err, out)
	}
	return strings.TrimSpace(string(out))
}
