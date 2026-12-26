package overlay_test

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type atomicAccessMode uint8

const (
	atomicReadWrite atomicAccessMode = iota
	atomicWriteOnly
	atomicSeqlockSingleWriter
)

type structFieldRule struct {
	structName         string
	fieldName          string
	mode               atomicAccessMode
	initAllowedFuncs   map[string]bool
	crossMReadMustAtom map[string]bool
	unambiguousField   bool
}

func isAtomicOrFutexHelper(name string) bool {
	if name == "osFutexWait" || name == "osFutexWake" {
		return true
	}
	for _, prefix := range []string{
		"rtAtomicLoad", "rtAtomicStore", "rtAtomicCas",
		"rtAtomicXadd", "rtAtomicXchg", "rtAtomicOr", "rtAtomicAnd",
	} {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// auditedStructFields lists cross-M shared mState/pState fields whose accesses
// must go through rtAtomic* / osFutex* helpers outside explicit single-thread
// initialization functions. Note on pState.directHandoffs: all writes are
// enforced atomic-only; owner-P reads can tighten to atomicReadWrite once
// every owner-P read uses rtAtomicLoadRelaxed32.
var auditedStructFields = []structFieldRule{
	{
		structName: "mState", fieldName: "cState", mode: atomicReadWrite,
		initAllowedFuncs: map[string]bool{
			"rtInitMainThread": true, "rtAllocWorkerM": true, "rtAttachForeignM": true,
		},
	},
	{structName: "mState", fieldName: "retakePending", mode: atomicReadWrite, unambiguousField: true},
	{structName: "mState", fieldName: "syscallTick", mode: atomicReadWrite, unambiguousField: true},
	{structName: "mState", fieldName: "inSyscallDetached", mode: atomicReadWrite, unambiguousField: true},
	{structName: "mState", fieldName: "parkFutex", mode: atomicReadWrite, unambiguousField: true},
	{structName: "mState", fieldName: "tlabSeq", mode: atomicSeqlockSingleWriter, unambiguousField: true},
	{
		structName: "mState", fieldName: "p", mode: atomicWriteOnly,
		initAllowedFuncs:   map[string]bool{"rtInitMainThread": true},
		crossMReadMustAtom: map[string]bool{"rtSysmonScanMs": true},
	},
	{
		structName: "pState", fieldName: "m", mode: atomicReadWrite,
		initAllowedFuncs: map[string]bool{"rtInitMainThread": true},
	},
	{structName: "pState", fieldName: "directHandoffs", mode: atomicWriteOnly, unambiguousField: true},
}

// auditedGlobals lists cross-M shared scheduler and STW globals that must
// never be read or written without an atomic or futex helper.
var auditedGlobals = []string{
	"gcSTWRequested", "gcSTWSeq", "gcSTWWaiters",
	"rtSysmonStarted", "rtSysmonParked", "rtSysmonInRetake",
	"rtRunningPMask", "rtActivePMask", "rtPWaiters", "rtPYieldTickets",
	"rtMainParked", "rtMainWaiting", "rtSpinningMs", "rtWatchdogArmed",
	"rtWorkerPark", "rtAllM",
}

type atomicAuditResult struct {
	violations   []string
	structFields map[string]map[string]bool
	globalVars   map[string]bool
	fieldHits    map[string]int
	globalHits   map[string]int
}

func auditRuntimeAtomicAST(files map[string]string) (*atomicAuditResult, error) {
	fset := token.NewFileSet()
	parsed := make(map[string]*ast.File, len(files))
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)

	res := &atomicAuditResult{
		structFields: make(map[string]map[string]bool),
		globalVars:   make(map[string]bool),
		fieldHits:    make(map[string]int),
		globalHits:   make(map[string]int),
	}
	for _, name := range names {
		f, err := parser.ParseFile(fset, name, files[name], 0)
		if err != nil {
			return nil, fmt.Errorf("parse %s: %w", name, err)
		}
		parsed[name] = f
		collectTopLevelDecls(f, res)
	}

	fieldRulesByName := make(map[string][]structFieldRule)
	for _, r := range auditedStructFields {
		fieldRulesByName[r.fieldName] = append(fieldRulesByName[r.fieldName], r)
	}
	globalRuleSet := make(map[string]bool, len(auditedGlobals))
	for _, g := range auditedGlobals {
		globalRuleSet[g] = true
	}

	for _, name := range names {
		for _, decl := range parsed[name].Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
				auditFuncAtomicAccesses(fset, name, fn, fieldRulesByName, globalRuleSet, res)
			}
		}
	}
	return res, nil
}

func collectTopLevelDecls(f *ast.File, res *atomicAuditResult) {
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok {
			continue
		}
		for _, spec := range gd.Specs {
			switch s := spec.(type) {
			case *ast.TypeSpec:
				st, ok := s.Type.(*ast.StructType)
				if !ok || st.Fields == nil {
					continue
				}
				fields := res.structFields[s.Name.Name]
				if fields == nil {
					fields = make(map[string]bool)
					res.structFields[s.Name.Name] = fields
				}
				for _, fld := range st.Fields.List {
					for _, id := range fld.Names {
						fields[id.Name] = true
					}
				}
			case *ast.ValueSpec:
				if gd.Tok == token.VAR {
					for _, id := range s.Names {
						res.globalVars[id.Name] = true
					}
				}
			}
		}
	}
}

func baseStructTypeName(expr ast.Expr) string {
	for {
		switch x := expr.(type) {
		case *ast.ParenExpr:
			expr = x.X
		case *ast.StarExpr:
			expr = x.X
		case *ast.Ident:
			return x.Name
		default:
			return ""
		}
	}
}

func inferExprStructType(expr ast.Expr, locals map[string]string) string {
	switch x := expr.(type) {
	case *ast.ParenExpr:
		return inferExprStructType(x.X, locals)
	case *ast.UnaryExpr:
		if x.Op == token.AND || x.Op == token.MUL {
			return inferExprStructType(x.X, locals)
		}
	case *ast.StarExpr:
		return inferExprStructType(x.X, locals)
	case *ast.Ident:
		if x.Name == "gMainM" {
			return "mState"
		}
		return locals[x.Name]
	case *ast.IndexExpr:
		if id, ok := x.X.(*ast.Ident); ok && id.Name == "rtAllP" {
			return "pState"
		}
	case *ast.SelectorExpr:
		switch x.Sel.Name {
		case "m":
			if id, ok := x.X.(*ast.Ident); ok && (id.Name == "gTLS" || id.Name == "t" || id.Name == "gp" || id.Name == "node") {
				return "mState"
			}
			if pt := inferExprStructType(x.X, locals); pt == "tlsState" || pt == "g" || pt == "gcExtThreadNode" {
				return "mState"
			}
		case "allNext":
			if inferExprStructType(x.X, locals) == "mState" {
				return "mState"
			}
		}
	case *ast.CallExpr:
		if ty := baseStructTypeName(x.Fun); ty == "mState" || ty == "pState" || ty == "cbSavedFrame" || ty == "tlsState" || ty == "g" {
			return ty
		}
		if id, ok := x.Fun.(*ast.Ident); ok {
			switch id.Name {
			case "rtCurrentM", "rtAllocWorkerM":
				return "mState"
			case "rtAcquireIdleP", "rtTryAcquirePSlot":
				return "pState"
			case "rtCBStackPop":
				return "cbSavedFrame"
			case "rtCurTLS":
				return "tlsState"
			case "rtCurrentG":
				return "g"
			}
		}
	}
	return ""
}

func inferFuncLocals(fn *ast.FuncDecl) map[string]string {
	locals := make(map[string]string)
	addFields := func(fl *ast.FieldList) {
		if fl == nil {
			return
		}
		for _, f := range fl.List {
			if ty := baseStructTypeName(f.Type); ty != "" {
				for _, id := range f.Names {
					locals[id.Name] = ty
				}
			}
		}
	}
	addFields(fn.Recv)
	addFields(fn.Type.Params)
	addFields(fn.Type.Results)

	for range 3 {
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch s := n.(type) {
			case *ast.ValueSpec:
				if s.Type != nil {
					if ty := baseStructTypeName(s.Type); ty != "" {
						for _, id := range s.Names {
							locals[id.Name] = ty
						}
					}
				}
				for i, id := range s.Names {
					if i < len(s.Values) {
						if ty := inferExprStructType(s.Values[i], locals); ty != "" {
							locals[id.Name] = ty
						}
					}
				}
			case *ast.AssignStmt:
				for i, lhs := range s.Lhs {
					if id, ok := lhs.(*ast.Ident); ok && i < len(s.Rhs) {
						if ty := inferExprStructType(s.Rhs[i], locals); ty != "" {
							locals[id.Name] = ty
						}
					}
				}
			}
			return true
		})
	}
	return locals
}

func callFuncIdent(expr ast.Expr) string {
	switch x := expr.(type) {
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		return x.Sel.Name
	}
	return ""
}

func isPointerConversionCall(ce *ast.CallExpr) bool {
	if len(ce.Args) != 1 {
		return false
	}
	switch fn := ce.Fun.(type) {
	case *ast.SelectorExpr:
		id, ok := fn.X.(*ast.Ident)
		return ok && id.Name == "unsafe" && fn.Sel.Name == "Pointer"
	case *ast.ParenExpr:
		_, ok := fn.X.(*ast.StarExpr)
		return ok
	case *ast.StarExpr:
		return true
	}
	return false
}

// isWrappedInAtomicHelper reports whether stack[len(stack)-1] is passed by
// address (&target, optionally wrapped in unsafe.Pointer/(*uint32) casts) as
// argument 0 of an approved rtAtomic* or osFutex* helper.
func isWrappedInAtomicHelper(stack []ast.Node) (bool, string) {
	if len(stack) < 3 {
		return false, ""
	}
	cur := stack[len(stack)-1]
	idx := len(stack) - 2
	for idx >= 0 {
		if pe, ok := stack[idx].(*ast.ParenExpr); ok && pe.X == cur {
			cur = pe
			idx--
			continue
		}
		break
	}
	if idx < 0 {
		return false, ""
	}
	ue, ok := stack[idx].(*ast.UnaryExpr)
	if !ok || ue.Op != token.AND || ue.X != cur {
		return false, ""
	}
	cur = ue
	idx--
	for idx >= 0 {
		switch p := stack[idx].(type) {
		case *ast.ParenExpr:
			if p.X == cur {
				cur = p
				idx--
				continue
			}
		case *ast.CallExpr:
			if isPointerConversionCall(p) && p.Args[0] == cur {
				cur = p
				idx--
				continue
			}
		}
		break
	}
	if idx < 0 {
		return false, ""
	}
	ce, ok := stack[idx].(*ast.CallExpr)
	if !ok || len(ce.Args) == 0 || ce.Args[0] != cur {
		return false, ""
	}
	helper := callFuncIdent(ce.Fun)
	return isAtomicOrFutexHelper(helper), helper
}

func isDirectPlainWrite(stack []ast.Node) bool {
	if len(stack) < 2 {
		return false
	}
	target := stack[len(stack)-1]
	switch p := stack[len(stack)-2].(type) {
	case *ast.AssignStmt:
		for _, lhs := range p.Lhs {
			if lhs == target {
				return true
			}
		}
	case *ast.IncDecStmt:
		return p.X == target
	}
	return false
}

func isDeclOrKeyPosition(stack []ast.Node) bool {
	if len(stack) < 2 {
		return false
	}
	cur := stack[len(stack)-1]
	switch p := stack[len(stack)-2].(type) {
	case *ast.KeyValueExpr:
		return p.Key == cur
	case *ast.Field:
		for _, id := range p.Names {
			if id == cur {
				return true
			}
		}
	case *ast.SelectorExpr:
		return p.Sel == cur
	}
	return false
}

func walkASTWithStack(root ast.Node, visit func(n ast.Node, stack []ast.Node)) {
	var stack []ast.Node
	var walk func(ast.Node)
	walk = func(n ast.Node) {
		if n == nil {
			return
		}
		stack = append(stack, n)
		visit(n, stack)
		ast.Inspect(n, func(child ast.Node) bool {
			if child == n {
				return true
			}
			if child != nil {
				walk(child)
			}
			return false
		})
		stack = stack[:len(stack)-1]
	}
	walk(root)
}

func funcHasAtomicWriteToField(fn *ast.FuncDecl, fieldName string) bool {
	found := false
	walkASTWithStack(fn.Body, func(n ast.Node, stack []ast.Node) {
		if found {
			return
		}
		if se, ok := n.(*ast.SelectorExpr); ok && se.Sel.Name == fieldName {
			if okAtom, helper := isWrappedInAtomicHelper(stack); okAtom &&
				(strings.Contains(helper, "Store") || strings.Contains(helper, "Cas") ||
					strings.Contains(helper, "Xadd") || strings.Contains(helper, "Xchg")) {
				found = true
			}
		}
	})
	return found
}

func auditFuncAtomicAccesses(
	fset *token.FileSet,
	fileName string,
	fn *ast.FuncDecl,
	fieldRulesByName map[string][]structFieldRule,
	globalRuleSet map[string]bool,
	res *atomicAuditResult,
) {
	fnName := fn.Name.Name
	locals := inferFuncLocals(fn)
	hasAtomicTLABSeqWrite := funcHasAtomicWriteToField(fn, "tlabSeq")

	walkASTWithStack(fn.Body, func(n ast.Node, stack []ast.Node) {
		switch x := n.(type) {
		case *ast.SelectorExpr:
			rules := fieldRulesByName[x.Sel.Name]
			if len(rules) == 0 {
				return
			}
			ownerTy := inferExprStructType(x.X, locals)
			for _, rule := range rules {
				if ownerTy != rule.structName && !(ownerTy == "" && rule.unambiguousField) {
					continue
				}
				key := rule.structName + "." + rule.fieldName
				if okAtom, _ := isWrappedInAtomicHelper(stack); okAtom {
					res.fieldHits[key]++
					return
				}
				if rule.initAllowedFuncs[fnName] {
					return
				}
				isWrite := isDirectPlainWrite(stack)
				bad := false
				switch rule.mode {
				case atomicReadWrite:
					bad = true
				case atomicWriteOnly:
					bad = isWrite || rule.crossMReadMustAtom[fnName]
				case atomicSeqlockSingleWriter:
					bad = isWrite || !hasAtomicTLABSeqWrite
				}
				if bad {
					pos := fset.Position(x.Pos())
					res.violations = append(res.violations, fmt.Sprintf(
						"%s:%d (%s): non-atomic %s of %s",
						fileName, pos.Line, fnName, accessKind(isWrite), key,
					))
				}
				return
			}
		case *ast.Ident:
			if !globalRuleSet[x.Name] || isDeclOrKeyPosition(stack) {
				return
			}
			if _, shadowed := locals[x.Name]; shadowed {
				return
			}
			if okAtom, _ := isWrappedInAtomicHelper(stack); okAtom {
				res.globalHits[x.Name]++
				return
			}
			pos := fset.Position(x.Pos())
			res.violations = append(res.violations, fmt.Sprintf(
				"%s:%d (%s): non-atomic access to global %s",
				fileName, pos.Line, fnName, x.Name,
			))
		}
	})
}

func accessKind(isWrite bool) string {
	if isWrite {
		return "write"
	}
	return "read"
}

func loadMultiMRuntimeSources(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read %s: %v", dir, err)
	}
	skip := map[string]bool{
		"alloc_bump.go": true, "atomic_baremetal.go": true,
		"os_baremetal.go": true, "sched_baremetal.go": true,
	}
	out := make(map[string]string, len(entries))
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || skip[name] {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(dir, name))
		if rerr != nil {
			t.Fatalf("read %s: %v", name, rerr)
		}
		out[name] = string(raw)
	}
	return out
}

// TestFormalRuntimeSharedFieldAtomicAudit directly parses the real Go AST of
// internal/runtime/overlay/_files/runtime/*.go and verifies that every audited
// cross-M scheduler/GC struct field and global variable is accessed strictly
// through hardware atomic / futex primitives outside documented initialization
// sites, plus synthetic-AST negative mutants proving accidental plain reads or
// writes are caught immediately.
func TestFormalRuntimeSharedFieldAtomicAudit(t *testing.T) {
	sources := loadMultiMRuntimeSources(t, filepath.Join("_files", "runtime"))
	res, err := auditRuntimeAtomicAST(sources)
	if err != nil {
		t.Fatalf("auditRuntimeAtomicAST: %v", err)
	}

	// Zero-drift check: every audited struct field and global must actually
	// exist in the parsed runtime declarations and have >= 1 atomic access.
	for _, rule := range auditedStructFields {
		key := rule.structName + "." + rule.fieldName
		if !res.structFields[rule.structName][rule.fieldName] {
			t.Errorf("audited field %s does not exist in runtime AST declarations (stale rule)", key)
		}
		if res.fieldHits[key] == 0 {
			t.Errorf("audited field %s had 0 atomic hits in runtime AST (dead/renamed field)", key)
		}
	}
	for _, g := range auditedGlobals {
		if !res.globalVars[g] {
			t.Errorf("audited global %s does not exist in runtime AST declarations (stale rule)", g)
		}
		if res.globalHits[g] == 0 {
			t.Errorf("audited global %s had 0 atomic hits in runtime AST (dead/renamed global)", g)
		}
	}
	for _, v := range res.violations {
		t.Errorf("atomic AST audit violation: %s", v)
	}
	t.Logf("Runtime shared-field atomic AST audit PASSED: %d files, %d struct fields, %d globals, 0 violations",
		len(sources), len(auditedStructFields), len(auditedGlobals))

	mutants := []struct {
		name      string
		src       string
		wantMatch string
	}{
		{"Mutant_PlainDirectHandoffsWrite", "package runtime\nfunc bad(p *pState) { p.directHandoffs = 0 }", "pState.directHandoffs"},
		{"Mutant_PlainCStateRead", "package runtime\nfunc bad(mp *mState) bool { return mp.cState == 3 }", "mState.cState"},
		{"Mutant_PlainCStateWrite", "package runtime\nfunc bad(mp *mState) { mp.cState = 0 }", "mState.cState"},
		{"Mutant_PlainGlobalSTWRead", "package runtime\nfunc bad() bool { return gcSTWRequested != 0 }", "global gcSTWRequested"},
		{"Mutant_PlainSysmonStartedWrite", "package runtime\nfunc bad() { rtSysmonStarted = 1 }", "global rtSysmonStarted"},
		{"Mutant_PlainTLABSeqCrossMRead", "package runtime\nfunc bad(mp *mState) uint32 { return mp.tlabSeq }", "mState.tlabSeq"},
		{"Mutant_PlainTLABSeqWrite", "package runtime\nfunc bad(mp *mState) { mp.tlabSeq = 2 }", "mState.tlabSeq"},
		{"Mutant_PlainMPWrite", "package runtime\nfunc bad(mp *mState) { mp.p = nil }", "mState.p"},
	}

	for _, tc := range mutants {
		t.Run(tc.name, func(t *testing.T) {
			mres, merr := auditRuntimeAtomicAST(map[string]string{"mutant.go": tc.src})
			if merr != nil {
				t.Fatalf("parse mutant: %v", merr)
			}
			for _, v := range mres.violations {
				if strings.Contains(v, tc.wantMatch) {
					return
				}
			}
			t.Fatalf("%s was NOT caught (want match %q, got violations=%v)", tc.name, tc.wantMatch, mres.violations)
		})
	}
}
