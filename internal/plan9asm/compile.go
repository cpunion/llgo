package plan9asm

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/xgo-dev/llgo/diag"
	"github.com/xgo-dev/llgo/target"
	"github.com/xgo-dev/p9ir"
)

// Explicit resource bounds enforced around p9ir preprocessing and parsing.
// p9ir bounds include recursion depth (32), macro expansion depth (16), and
// GLOBL/DATA byte size (64 MiB), and delegates input/include/output byte
// budgets to the caller.
const (
	maxInputFileBytes    = 4 << 20  // 4 MiB per .s source file
	maxIncludeFileBytes  = 4 << 20  // 4 MiB per #include file
	maxTotalIncludeBytes = 16 << 20 // 16 MiB total included bytes per .s file
	maxExpandedBytes     = 16 << 20 // 16 MiB preprocessed output per .s file
	maxGloblSize         = 64 << 20 // 64 MiB cap per GLOBL declaration
)

const builtinTextflagH = `
#define NOPROF 1
#define DUPOK 2
#define NOSPLIT 4
#define RODATA 8
#define NOPTR 16
#define WRAPPER 32
#define NEEDCTXT 64
#define LOCAL 128
#define TLSBSS 256
#define NOFRAME 512
#define REFLECTMETHOD 1024
#define TOPFRAME 2048
#define ABIWRAPPER 4096
`

const builtinFuncdataH = `
#define PCDATA_UnsafePoint 0
#define PCDATA_StackMapIndex 1
#define PCDATA_InlTreeIndex 2
#define PCDATA_ArgLiveIndex 3
#define FUNCDATA_ArgsPointerMaps 0
#define FUNCDATA_LocalsPointerMaps 1
#define FUNCDATA_InlTree 2
#define FUNCDATA_OpenCodedDeferInfo 3
#define FUNCDATA_ArgInfo 4
#define FUNCDATA_ArgLiveInfo 5
#define FUNCDATA_WrapInfo 6
#define PCDATA_UnsafePointSafe -1
#define PCDATA_UnsafePointUnsafe -2
#define PCDATA_Restart1 -3
#define PCDATA_Restart2 -4
#define PCDATA_RestartAtEntry -5
#define GO_ARGS FUNCDATA $FUNCDATA_ArgsPointerMaps, go_args_stackmap(SB)
#define GO_RESULTS_INITIALIZED PCDATA $PCDATA_StackMapIndex, $1
#define NO_LOCAL_POINTERS FUNCDATA $FUNCDATA_LocalsPointerMaps, runtime·no_pointers_stackmap(SB)
`

type sigKey struct {
	sym string
	abi ABI
}

// Compile preprocesses, parses, and translates one or more Go Plan 9 assembly
// (.s) files into portable LLVM IR text (.ll) via github.com/xgo-dev/p9ir.
// Diagnostics across all input files are accumulated into a structured *Error.
func Compile(cfg Config, files []SourceFile) (*CompiledUnit, error) {
	var bag diag.Bag
	if cfg.Target == nil {
		addErr(&bag, "PLAN9001", "", 0, "plan9asm: missing target spec")
		return nil, newDiagError(&bag)
	}
	arch, err := p9irArchFor(cfg.Target.GOARCH)
	if err != nil {
		addErr(&bag, "PLAN9002", "", 0, "%v", err)
		return nil, newDiagError(&bag)
	}
	ptrSize, err := effectivePtrSize(cfg.Target)
	if err != nil {
		addErr(&bag, "PLAN9002", "", 0, "%v", err)
		return nil, newDiagError(&bag)
	}

	triple := effectiveTriple(cfg.Target)
	id := cfg.ID
	if id == "" {
		id = cfg.PkgPath + ".plan9asm"
		if cfg.PkgPath == "" {
			id = "plan9asm"
		}
	}

	defines := buildDefines(cfg.Target, cfg.Defines)
	callerSigs, callerABIMask := indexCallerSigs(cfg.PkgPath, cfg.Sigs)

	unit := &CompiledUnit{ID: id}
	for fileIdx, sf := range files {
		fileName := sf.Name
		if fileName == "" {
			fileName = "<asm>"
		}
		if len(sf.Data) > maxInputFileBytes {
			addErr(&bag, "PLAN9010", fileName, 0, "source size %d exceeds %d-byte limit", len(sf.Data), maxInputFileBytes)
			continue
		}
		src := string(sf.Data)
		if !hasNonCommentCode(src) {
			continue
		}

		readInclude := makeIncludeReader(cfg.Headers, maxIncludeFileBytes, maxTotalIncludeBytes)
		ppSrc, err := p9ir.PreprocessAssemblySource(src, p9ir.AssemblyPreprocessOptions{
			FileName:    fileName,
			Defines:     defines,
			ReadInclude: readInclude,
		})
		if err != nil {
			addErr(&bag, "PLAN9020", fileName, parseDiagLine(err.Error()), "preprocess: %v", err)
			continue
		}
		if len(ppSrc) > maxExpandedBytes {
			addErr(&bag, "PLAN9010", fileName, 0, "preprocessed size %d exceeds %d-byte limit", len(ppSrc), maxExpandedBytes)
			continue
		}
		if !hasNonCommentCode(ppSrc) {
			// Empty/comment-only marker .s file (e.g. internal/cpu/cpu.s or #ifdef-disabled file).
			continue
		}

		parsed, err := p9ir.Parse(arch, ppSrc)
		if err != nil {
			addErr(&bag, "PLAN9030", fileName, parseDiagLine(err.Error()), "parse: %v", err)
			continue
		}
		if len(parsed.Funcs) == 0 && len(parsed.Data) == 0 && len(parsed.Globl) == 0 {
			continue
		}

		limitFailed := false
		for _, g := range parsed.Globl {
			if g.Size < 0 || g.Size > maxGloblSize {
				addErr(&bag, "PLAN9010", fileName, 0, "GLOBL %s size %d exceeds %d-byte limit", g.Sym, g.Size, maxGloblSize)
				limitFailed = true
			}
		}
		if limitFailed {
			continue
		}

		// Detect dual-ABI symbols (both ABI0 and ABIInternal/default present in
		// this file or caller signatures) so ABI0 gets a distinct ".abi0" suffix.
		dualABI := detectDualABISymbols(cfg.PkgPath, fileIdx, parsed.Funcs, callerABIMask)

		resolveSym := func(raw string) string {
			sym, abi, fileLocal := CanonicalSym(cfg.PkgPath, raw)
			if fileLocal {
				sym = fmt.Sprintf("%s$f%d", sym, fileIdx)
			}
			if abi == ABI0 && dualABI[sym] {
				sym += ".abi0"
			}
			return sym
		}

		// Build per-file p9ir signature map keyed by resolved symbol name.
		fileSigs := make(map[string]p9ir.FuncSig, len(callerSigs)+len(parsed.Funcs))
		for key, fs := range callerSigs {
			resolved := resolveCallerSigName(key.sym, key.abi, dualABI)
			fileSigs[resolved] = toP9IRFuncSig(resolved, fs, ptrSize)
		}
		funcSyms := make([]string, 0, len(parsed.Funcs))
		for _, fn := range parsed.Funcs {
			baseSym, abi, fileLocal := CanonicalSym(cfg.PkgPath, fn.Sym)
			resolved := resolveSym(fn.Sym)
			funcSyms = append(funcSyms, resolved)

			if fs, ok := lookupCallerSig(cfg.PkgPath, baseSym, resolved, abi, fileLocal, callerSigs); ok {
				fileSigs[resolved] = toP9IRFuncSig(resolved, fs, ptrSize)
			} else if _, exists := fileSigs[resolved]; !exists {
				fileSigs[resolved] = p9ir.FuncSig{
					Name: resolved,
					Ret:  p9ir.Void,
				}
			}
		}

		globalSet := make(map[string]struct{}, len(parsed.Globl)+len(parsed.Data))
		for _, g := range parsed.Globl {
			globalSet[resolveSym(g.Sym)] = struct{}{}
		}
		for _, d := range parsed.Data {
			globalSet[resolveSym(d.Sym)] = struct{}{}
		}
		globalSyms := make([]string, 0, len(globalSet))
		for sym := range globalSet {
			globalSyms = append(globalSyms, sym)
		}
		slices.Sort(globalSyms)

		volatileGlobals := canonicalizeVolatileGlobals(cfg.PkgPath, cfg.VolatileGlobals, resolveSym)

		irText, err := p9ir.Translate(parsed, p9ir.Options{
			TargetTriple:    triple,
			ResolveSym:      resolveSym,
			Sigs:            fileSigs,
			Goarch:          cfg.Target.GOARCH,
			AnnotateSource:  cfg.AnnotateSource,
			VolatileGlobals: volatileGlobals,
		})
		if err != nil {
			addErr(&bag, "PLAN9040", fileName, parseDiagLine(err.Error()), "translate: %v", err)
			continue
		}

		cf := CompiledFile{
			Name:    fileName,
			IR:      irText,
			Hash:    hashCompiledFile(triple, cfg.PkgPath, fileName, irText),
			Funcs:   funcSyms,
			Globals: globalSyms,
		}
		unit.Files = append(unit.Files, cf)
	}

	if bag.HasErrors() {
		return nil, newDiagError(&bag)
	}
	unit.Hash = hashCompiledUnit(id, triple, cfg.PkgPath, unit.Files)
	return unit, nil
}

func addErr(bag *diag.Bag, code, file string, line int, format string, args ...any) {
	bag.Add(diag.Diagnostic{
		Severity: diag.SeverityError,
		Code:     code,
		Message:  fmt.Sprintf(format, args...),
		Span:     diag.Span{File: file, Line: line},
	})
}

func newDiagError(bag *diag.Bag) error {
	return &Error{Diagnostics: bag.All()}
}

func parseDiagLine(msg string) int {
	if idx := strings.Index(msg, "line "); idx >= 0 {
		rest := msg[idx+len("line "):]
		n := 0
		for n < len(rest) && rest[n] >= '0' && rest[n] <= '9' {
			n++
		}
		if n > 0 {
			if v, err := strconv.Atoi(rest[:n]); err == nil && v > 0 {
				return v
			}
		}
	}
	// Match "<file>:<line>:" prefix produced by preprocessor errors.
	if c1 := strings.IndexByte(msg, ':'); c1 > 0 && c1+1 < len(msg) {
		rest := msg[c1+1:]
		n := 0
		for n < len(rest) && rest[n] >= '0' && rest[n] <= '9' {
			n++
		}
		if n > 0 && n < len(rest) && rest[n] == ':' {
			if v, err := strconv.Atoi(rest[:n]); err == nil && v > 0 {
				return v
			}
		}
	}
	return 0
}

func effectivePtrSize(spec *target.Spec) (int64, error) {
	if ps := spec.PtrSize(); ps == 4 || ps == 8 {
		return ps, nil
	}
	switch spec.GOARCH {
	case "386", "arm", "wasm", "mips", "mipsle", "riscv":
		return 4, nil
	case "amd64", "arm64", "loong64", "mips64", "mips64le", "ppc64", "ppc64le", "riscv64", "s390x", "wasm64":
		return 8, nil
	default:
		return 0, fmt.Errorf("plan9asm: cannot determine pointer width for GOARCH %q", spec.GOARCH)
	}
}

func indexCallerSigs(pkgPath string, rawSigs map[string]FuncSig) (map[sigKey]FuncSig, map[string]uint8) {
	sigs := make(map[sigKey]FuncSig, len(rawSigs))
	abiMask := make(map[string]uint8, len(rawSigs))
	for rawKey, fs := range rawSigs {
		canon, symABI, _ := CanonicalSym(pkgPath, rawKey)
		effABI := fs.ABI
		if effABI == ABIDefault {
			effABI = symABI
		}
		sigs[sigKey{sym: canon, abi: effABI}] = fs
		abiMask[canon] |= 1 << uint(effABI)
		// If caller supplied an unqualified short symbol name, also record its
		// package-qualified form in abiMask for dual-ABI detection.
		if pkgPath != "" && !strings.ContainsAny(canon, "./") {
			qual := pkgPath + "." + canon
			abiMask[qual] |= 1 << uint(effABI)
		}
	}
	return sigs, abiMask
}

func detectDualABISymbols(pkgPath string, fileIdx int, funcs []p9ir.Func, callerABIMask map[string]uint8) map[string]bool {
	seen := make(map[string]uint8, len(callerABIMask)+len(funcs))
	for sym, mask := range callerABIMask {
		seen[sym] |= mask
	}
	for _, fn := range funcs {
		sym, abi, fileLocal := CanonicalSym(pkgPath, fn.Sym)
		if fileLocal {
			sym = fmt.Sprintf("%s$f%d", sym, fileIdx)
		}
		seen[sym] |= 1 << uint(abi)
	}
	const (
		bitDefault  = uint8(1 << ABIDefault)
		bitABI0     = uint8(1 << ABI0)
		bitInternal = uint8(1 << ABIInternal)
	)
	dual := make(map[string]bool)
	for sym, mask := range seen {
		if (mask&bitABI0) != 0 && (mask&(bitInternal|bitDefault)) != 0 {
			dual[sym] = true
		}
	}
	return dual
}

func resolveCallerSigName(sym string, abi ABI, dualABI map[string]bool) string {
	if abi == ABI0 && dualABI[sym] {
		return sym + ".abi0"
	}
	return sym
}

func lookupCallerSig(pkgPath, baseSym, resolved string, abi ABI, fileLocal bool, sigs map[sigKey]FuncSig) (FuncSig, bool) {
	if fs, ok := sigs[sigKey{sym: baseSym, abi: abi}]; ok {
		return fs, true
	}
	if fileLocal {
		if fs, ok := sigs[sigKey{sym: resolved, abi: abi}]; ok {
			return fs, true
		}
	}
	if abi != ABIDefault {
		if fs, ok := sigs[sigKey{sym: baseSym, abi: ABIDefault}]; ok {
			return fs, true
		}
	}
	if short, ok := shortSymbolName(pkgPath, baseSym); ok {
		if fs, ok := sigs[sigKey{sym: short, abi: abi}]; ok {
			return fs, true
		}
		if abi != ABIDefault {
			if fs, ok := sigs[sigKey{sym: short, abi: ABIDefault}]; ok {
				return fs, true
			}
		}
	}
	return FuncSig{}, false
}

func canonicalizeVolatileGlobals(pkgPath string, raw map[string]bool, resolveSym func(string) string) map[string]bool {
	if len(raw) == 0 {
		return nil
	}
	out := make(map[string]bool, len(raw)*2)
	for k, v := range raw {
		if !v {
			continue
		}
		out[k] = true
		resolved := resolveSym(k)
		out[resolved] = true
		_, _, fileLocal := CanonicalSym(pkgPath, k)
		if fileLocal {
			// p9ir appends "$localdata" to file-local DATA/GLOBL symbols.
			out[resolved+"$localdata"] = true
		}
		if pkgPath != "" && !strings.ContainsAny(k, "./\u00b7<>") {
			out[pkgPath+"."+k] = true
		}
	}
	return out
}

// hasNonCommentCode reports whether src contains any non-whitespace token
// outside // line comments and /* ... */ block comments.
func hasNonCommentCode(src string) bool {
	n := len(src)
	i := 0
	for i < n {
		c := src[i]
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' || c == ';' {
			i++
			continue
		}
		if c == '/' && i+1 < n {
			if src[i+1] == '/' {
				i += 2
				for i < n && src[i] != '\n' {
					i++
				}
				continue
			}
			if src[i+1] == '*' {
				i += 2
				for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
					i++
				}
				if i+1 < n {
					i += 2
				} else {
					i = n
				}
				continue
			}
		}
		return true
	}
	return false
}

func buildDefines(spec *target.Spec, extra map[string]string) []string {
	// Pass an explicit empty env map so host GOAMD64/GOARM/GO386 env vars never
	// perturb reproducible cross-compilation builds.
	defs := p9ir.GoAssemblerDefinesWithEnv(spec.GOOS, spec.GOARCH, map[string]string{})
	if len(extra) == 0 {
		return defs
	}
	keys := make([]string, 0, len(extra))
	for k := range extra {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		v := strings.TrimSpace(extra[k])
		if v == "" {
			defs = append(defs, k)
		} else {
			defs = append(defs, k+"="+v)
		}
	}
	return defs
}

func makeIncludeReader(headers map[string]string, maxSingle, maxTotal int) func(parent, name string) (string, []byte, error) {
	totalIncluded := 0
	return func(parent, name string) (string, []byte, error) {
		clean := path.Clean(strings.ReplaceAll(name, `\`, "/"))
		base := path.Base(clean)

		var resolvedName string
		var body []byte
		found := false
		if headers != nil {
			if s, ok := headers[name]; ok {
				resolvedName, body, found = name, []byte(s), true
			} else if s, ok := headers[clean]; ok {
				resolvedName, body, found = clean, []byte(s), true
			} else if s, ok := headers[base]; ok {
				resolvedName, body, found = base, []byte(s), true
			}
		}
		if !found {
			switch base {
			case "textflag.h":
				resolvedName, body, found = "textflag.h", []byte(builtinTextflagH), true
			case "funcdata.h":
				resolvedName, body, found = "funcdata.h", []byte(builtinFuncdataH), true
			case "go_asm.h":
				resolvedName, body, found = "go_asm.h", nil, true
			default:
				return "", nil, fmt.Errorf("header %q not found in Config.Headers", name)
			}
		}
		if len(body) > maxSingle {
			return "", nil, fmt.Errorf("header %q size %d exceeds %d-byte limit", resolvedName, len(body), maxSingle)
		}
		totalIncluded += len(body)
		if totalIncluded > maxTotal {
			return "", nil, fmt.Errorf("cumulative included header bytes %d exceeds %d-byte limit", totalIncluded, maxTotal)
		}
		return resolvedName, body, nil
	}
}

func shortSymbolName(pkgPath, canon string) (string, bool) {
	if pkgPath == "" {
		return "", false
	}
	prefix := pkgPath + "."
	if strings.HasPrefix(canon, prefix) {
		return strings.TrimPrefix(canon, prefix), true
	}
	return "", false
}

func alignUp(off, align int64) int64 {
	if align <= 1 {
		return off
	}
	rem := off % align
	if rem == 0 {
		return off
	}
	return off + (align - rem)
}

func toP9IRFuncSig(name string, fs FuncSig, ptrSize int64) p9ir.FuncSig {
	args := make([]p9ir.LLVMType, len(fs.Params))
	params := make([]p9ir.FrameSlot, len(fs.Params))
	var off int64
	for i, s := range fs.Params {
		sz := s.Kind.Size(ptrSize)
		al := min(sz, ptrSize)
		if s.HasOffset || s.Offset > 0 {
			off = s.Offset
		} else {
			off = alignUp(off, al)
		}
		lt := s.Kind.llvmType(ptrSize)
		args[i] = lt
		params[i] = p9ir.FrameSlot{
			Offset: off,
			Type:   lt,
			Index:  i,
			Field:  -1,
			Name:   s.Name,
		}
		off += sz
	}

	off = alignUp(off, ptrSize)
	results := make([]p9ir.FrameSlot, len(fs.Results))
	resTypes := make([]string, len(fs.Results))
	for i, s := range fs.Results {
		sz := s.Kind.Size(ptrSize)
		al := min(sz, ptrSize)
		if s.HasOffset || s.Offset > 0 {
			off = s.Offset
		} else {
			off = alignUp(off, al)
		}
		lt := s.Kind.llvmType(ptrSize)
		resTypes[i] = string(lt)
		results[i] = p9ir.FrameSlot{
			Offset: off,
			Type:   lt,
			Index:  i,
			Field:  -1,
			Name:   s.Name,
		}
		off += sz
	}

	var ret p9ir.LLVMType
	switch len(resTypes) {
	case 0:
		ret = p9ir.Void
	case 1:
		ret = p9ir.LLVMType(resTypes[0])
	default:
		ret = p9ir.LLVMType("{ " + strings.Join(resTypes, ", ") + " }")
	}

	return p9ir.FuncSig{
		Name: name,
		Args: args,
		Ret:  ret,
		Frame: p9ir.FrameLayout{
			Params:  params,
			Results: results,
		},
	}
}

func effectiveTriple(spec *target.Spec) string {
	if spec.Triple != "" {
		return spec.Triple
	}
	switch spec.GOOS {
	case "darwin":
		switch spec.GOARCH {
		case "arm64":
			return "arm64-apple-macosx14.0.0"
		case "amd64":
			return "x86_64-apple-macosx14.0.0"
		}
	case "linux":
		switch spec.GOARCH {
		case "amd64":
			return "x86_64-unknown-linux-gnu"
		case "arm64":
			return "aarch64-unknown-linux-gnu"
		case "386":
			return "i686-unknown-linux-gnu"
		case "arm":
			return "armv7-unknown-linux-gnueabihf"
		}
	case "windows":
		switch spec.GOARCH {
		case "amd64":
			return "x86_64-pc-windows-msvc"
		case "arm64":
			return "aarch64-pc-windows-msvc"
		case "386":
			return "i686-pc-windows-msvc"
		}
	case "wasip1":
		return "wasm32-unknown-wasi"
	case "js":
		return "wasm32-unknown-unknown"
	}
	return spec.GOARCH + "-unknown-" + spec.GOOS
}

func hashCompiledFile(triple, pkgPath, name, irText string) [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeStr := func(s string) {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
		h.Write(buf[:])
		h.Write([]byte(s))
	}
	h.Write([]byte("llgo-plan9asm-p9ir-v2\x00"))
	writeStr(triple)
	writeStr(pkgPath)
	writeStr(name)
	writeStr(irText)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func hashCompiledUnit(id, triple, pkgPath string, files []CompiledFile) [32]byte {
	h := sha256.New()
	var buf [8]byte
	writeStr := func(s string) {
		binary.LittleEndian.PutUint64(buf[:], uint64(len(s)))
		h.Write(buf[:])
		h.Write([]byte(s))
	}
	h.Write([]byte("llgo-plan9asm-unit-v2\x00"))
	writeStr(id)
	writeStr(triple)
	writeStr(pkgPath)
	binary.LittleEndian.PutUint64(buf[:], uint64(len(files)))
	h.Write(buf[:])
	for i := range files {
		h.Write(files[i].Hash[:])
	}
	var out [32]byte
	h.Sum(out[:0])
	return out
}
