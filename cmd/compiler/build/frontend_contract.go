// Copyright 2026 The XGo Authors (xgo.dev). All rights reserved.
// Use of this source code is governed by the Apache License, Version 2.0.

package build

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/xgo-dev/llgo/cmd/compiler/cl"
	"github.com/xgo-dev/llgo/cmd/compiler/frontcache"
	"github.com/xgo-dev/llgo/cmd/compiler/goescape"
	"github.com/xgo-dev/llgo/cmd/compiler/optlevel"
	"github.com/xgo-dev/llgo/cmd/compiler/ssaopt"
	"github.com/xgo-dev/llgo/directive"
	"github.com/xgo-dev/llgo/ssa"
	"github.com/xgo-dev/llgo/ssa/ssautil"
	"github.com/xgo-dev/llgo/types"
)

type consumerContractResult struct {
	SurfaceLocal string            `json:"surface_local"`
	Symbols      map[string]string `json:"symbols,omitempty"`
	InlineBodies map[string]string `json:"inline_bodies,omitempty"`
}

func contractFuncID(pkgID string, fn *ssa.Function) string {
	if pkgID == "" || fn == nil || fn.Pkg == nil || fn.Signature == nil {
		return ""
	}
	name := fn.Name()
	if name == "" || name == "init" || name == "_" || fn.Parent() != nil || fn.Synthetic != "" || fn.Origin() != nil {
		return ""
	}
	if recv := fn.Signature.Recv(); recv != nil {
		if named, ok := types.Unalias(recv.Type()).(*types.Named); ok && named.Obj() != nil {
			return pkgID + ".(" + named.Obj().Name() + ")." + name
		}
		return ""
	}
	return pkgID + "." + name
}

// contractSymbolID returns the canonical per-symbol contract key for exported
// non-generic top-level functions and exported methods on package-scoped named
// types (exported or unexported, both value and pointer receivers). Unexported
// functions/methods, init, closures, synthetic wrappers, function-local type
// methods, and generics return "" and are covered by SurfaceLocal instead.
func contractSymbolID(pkgID string, fn *ssa.Function) string {
	if pkgID == "" || fn == nil || fn.Pkg == nil || fn.Signature == nil {
		return ""
	}
	name := fn.Name()
	if name == "" || name == "init" || name == "_" || !ast.IsExported(name) ||
		fn.Parent() != nil || fn.Synthetic != "" || fn.Origin() != nil ||
		fn.TypeParams().Len() > 0 || fn.Signature.RecvTypeParams().Len() > 0 {
		return ""
	}
	if recv := fn.Signature.Recv(); recv != nil {
		rt := types.Unalias(recv.Type())
		isPkgScoped := func(named *types.Named) bool {
			if named == nil || named.Obj() == nil {
				return false
			}
			obj := named.Obj()
			return obj.Pkg() != nil && obj.Pkg() == fn.Pkg.Pkg && obj.Parent() == obj.Pkg().Scope()
		}
		if named, ok := rt.(*types.Named); ok && isPkgScoped(named) {
			return pkgID + ".(" + named.Obj().Name() + ")." + name
		}
		if ptr, ok := rt.(*types.Pointer); ok {
			if named, ok := types.Unalias(ptr.Elem()).(*types.Named); ok && isPkgScoped(named) {
				return pkgID + ".(*" + named.Obj().Name() + ")." + name
			}
		}
		return ""
	}
	return pkgID + "." + name
}

func (f *frontendCache) crossPackageInliningEnabled() bool {
	// Match cl.context.importInlineBody: even when LLGO_DEV_INCREMENTAL=1 skips
	// importing serialized bodies from .llgoex, codegen can still inline
	// already-built dependency SSA bodies whenever OptLevel != O0.
	return !f.ctx.frontendOptions.DisableInlineBodyImports &&
		(f.ctx.buildConf == nil || f.ctx.buildConf.OptLevel != optlevel.O0)
}

func (f *frontendCache) consumerContractPath(input string) string {
	return filepath.Join(f.ctx.ensureCacheManager().root, "frontend", "consumer-v7-"+input)
}

func (f *frontendCache) loadConsumerContract(input string) (consumerContractResult, bool) {
	if input == "" {
		return consumerContractResult{}, false
	}
	data, err := os.ReadFile(f.consumerContractPath(input))
	if err != nil || len(data) <= 64 {
		return consumerContractResult{}, false
	}
	payload := data[:len(data)-64]
	if string(data[len(data)-64:]) != frontendDigest(append([]byte(input), payload...)) {
		return consumerContractResult{}, false
	}
	var res consumerContractResult
	if json.Unmarshal(payload, &res) != nil || res.SurfaceLocal == "" {
		return consumerContractResult{}, false
	}
	return res, true
}

func (f *frontendCache) storeConsumerContract(input string, res consumerContractResult) {
	if input == "" || res.SurfaceLocal == "" {
		return
	}
	if payload, err := json.Marshal(res); err == nil {
		raw := append(payload, frontendDigest(append([]byte(input), payload...))...)
		_ = writeFileAtomicBytes(f.consumerContractPath(input), raw)
	}
}

// consumerContract returns a narrower surface input and per-symbol contract
// digests (escape summaries, inline costs, and inline bodies when cross-package
// inlining is enabled) so unaffected downstream consumers can cut off before
// SSA construction and LLVM lowering. The producer, executable, and link still
// depend on the complete source.
func (f *frontendCache) consumerContract(p Package, input, local string) consumerContractResult {
	fallback := consumerContractResult{SurfaceLocal: local}
	c := f.ctx
	if p.Module == nil || moduleVersion(p.Module) != "" || p.Name == "main" || p.ForTest != "" ||
		p.AltPkg != nil || isRuntimePkg(p.PkgPath) || p.SSA == nil || p.cachedPkgInputs == nil || c.mode != ModeBuild ||
		c.buildConf == nil || c.buildConf.Coverage != nil || c.buildConf.Goarch == "wasm" ||
		len(c.patchFiles[p.PkgPath]) != 0 || len(c.buildConf.GlobalRewrites[p.PkgPath]) != 0 {
		return fallback
	}
	sec := *p.cachedPkgInputs
	if len(sec.OtherFiles)+len(sec.LLGoFiles)+len(sec.CgoLDFlags) != 0 {
		return fallback
	}

	// A declaration-only load has no SSA to inspect. A prior certificate
	// names the exact producer inputs, including its dependency surface contracts.
	if cached, ok := f.loadConsumerContract(input); ok {
		return cached
	}
	if len(p.Syntax) == 0 {
		return fallback
	}
	kind, _ := cl.PkgKindOf(p.Types)
	if kind != cl.PkgNormal {
		return fallback
	}
	// Bare unit-test fixtures without a full frontend SSA program keep the
	// lightweight pre-SSA pure-scalar fallback path.
	if c.progSSA == nil || c.dedup == nil || f.owners == nil {
		return f.consumerScalarContract(p, input, local)
	}
	return f.computeExportContract(p, input, local)
}

func (f *frontendCache) consumerScalarContract(p Package, input, local string) consumerContractResult {
	fallback := consumerContractResult{SurfaceLocal: local}
	c := f.ctx
	sec := *p.cachedPkgInputs
	sec.GoFiles = slices.Clone(sec.GoFiles)
	byName := make(map[string]*fileDigest, len(sec.GoFiles))
	for i := range sec.GoFiles {
		byName[sec.GoFiles[i].Path] = &sec.GoFiles[i]
	}
	var checked []string
	var inlineBodies map[string]string
	changed := false
	for _, file := range p.Syntax {
		tf := p.SSA.Prog.Fset.File(file.Pos())
		if tf == nil || byName[tf.Name()] == nil {
			continue
		}
		digest := byName[tf.Name()]
		var data []byte
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil || fd.Type.TypeParams != nil {
				continue
			}
			if p.TypesInfo == nil {
				continue
			}
			obj, _ := p.TypesInfo.Defs[fd.Name].(*types.Func)
			if obj == nil {
				continue
			}
			fn := p.SSA.Prog.FuncValue(obj)
			if fn == nil || fn.LinkName != "" || fn.ExportName != "" || fn.CallKind() != ssa.CallGo || fn.Syntax() != fd || !consumerScalarSignature(fn.Signature) ||
				!scalarSourceCandidate(fd.Body, p.TypesInfo) {
				continue
			}
			if c.buildTrace != nil && len(fn.Blocks) == 0 {
				checked = append(checked, fn.String())
			}
			if !p.SSA.BuildFunction(fn) || !consumerScalarBody(fn) {
				continue
			}
			// Under optimization an unannotated scalar body may still be
			// imported, including through a nested inline call. Track its body
			// digest separately so only callers referencing it invalidate.
			isInlineable := c.buildConf.OptLevel != optlevel.O0 && !fn.NoInline && cl.FrontendBodyFitsInlineBudget(fn)
			cid := ""
			if isInlineable {
				cid = contractFuncID(p.ID, fn)
				if cid == "" {
					continue
				}
			}
			if data == nil {
				src, ok := c.buildConf.Overlay[tf.Name()]
				if !ok {
					var err error
					src, err = os.ReadFile(tf.Name())
					if err != nil {
						return fallback
					}
				}
				// The manifest and the checked syntax must describe the same file.
				if tf.Size() != len(src) || digestBytes(src) != digest.ContentHash {
					return fallback
				}
				data = bytes.Clone(src)
			}
			start, end := tf.Offset(fd.Body.Lbrace)+1, tf.Offset(fd.Body.Rbrace)
			body := data[start:end]
			// Line directives may change positions even outside this function.
			if bytes.Contains(body, []byte("//")) || bytes.Contains(body, []byte("/*")) {
				continue
			}
			if isInlineable {
				if inlineBodies == nil {
					inlineBodies = make(map[string]string)
				}
				inlineBodies[cid] = frontendDigest(body)
			}
			for i, b := range body {
				if b != '\n' && b != '\r' {
					body[i] = ' '
				}
			}
		}
		if data != nil {
			changed = true
			digest.ContentHash = "scalar-body-v1:" + digestBytes(data)
		}
	}
	if len(checked) != 0 {
		sort.Strings(checked)
		c.buildTrace.startCoordinator("check consumer bodies", map[string]any{"package": p.ID, "functions": checked}).done()
	}
	key := local
	if changed {
		m := f.manifestTemplate()
		m.pkg = sec
		m.pkg.DeadInits, m.pkg.FrontendInputs = nil, ""
		key = m.Fingerprint()
	}
	res := consumerContractResult{SurfaceLocal: key, InlineBodies: inlineBodies}
	f.storeConsumerContract(input, res)
	return res
}

func contractTypeQualifier(pkg *types.Package) string {
	if pkg == nil {
		return ""
	}
	return pkg.Path()
}

func isLocalNamedContractType(t types.Type) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if ptr, ok := t.(*types.Pointer); ok {
		t = types.Unalias(ptr.Elem())
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj() == nil {
		return false
	}
	obj := named.Obj()
	return obj.Pkg() != nil && obj.Parent() != nil && obj.Parent() != obj.Pkg().Scope()
}

func contractSurfaceFuncID(fn *ssa.Function, defaultID string) string {
	if fn != nil && fn.Signature != nil {
		if recv := fn.Signature.Recv(); recv != nil && isLocalNamedContractType(recv.Type()) {
			return fn.String() + "|" + types.TypeString(fn.Signature, contractTypeQualifier) + "|" + fn.Synthetic
		}
	}
	return defaultID
}

func hasUnsupportedContractDirectives(p Package) bool {
	if p == nil || p.Package == nil || p.Types == nil {
		return true
	}
	if plan := p.cgoPlans[p.Package]; plan != nil && len(plan.preambles) > 0 {
		return true
	}
	for _, name := range p.Types.Scope().Names() {
		if v, ok := p.Types.Scope().Lookup(name).(*types.Var); ok && v.Locality() != directive.LocalityNone {
			return true
		}
	}
	for _, file := range p.Syntax {
		for _, group := range file.Comments {
			if directive.HasClosureEnv(group) {
				return true
			}
			for _, c := range group.List {
				text := c.Text
				if strings.HasPrefix(text, "//llgo:") ||
					strings.HasPrefix(text, "//go:linkname") ||
					strings.HasPrefix(text, "//go:cgo_") {
					return true
				}
			}
		}
	}
	return false
}

func hasGenericFuncDecl(p Package) bool {
	for _, file := range p.Syntax {
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok {
				continue
			}
			if fd.Type != nil && fd.Type.TypeParams != nil && len(fd.Type.TypeParams.List) > 0 {
				return true
			}
			if fd.Recv != nil && len(fd.Recv.List) > 0 {
				rt := fd.Recv.List[0].Type
				if star, ok := rt.(*ast.StarExpr); ok {
					rt = star.X
				}
				switch rt.(type) {
				case *ast.IndexExpr, *ast.IndexListExpr:
					return true
				}
			}
		}
	}
	return false
}

// pureScalarSourceDigest hashes the exact raw Go source body of a proven
// pure-scalar leaf function (no calls, memory, closures, loops, local types,
// or references outside its own parameters/locals and universe builtins).
// All other inlineable functions fall back conservatively to the producer's
// full local source digest instead of attempting handwritten SSA equivalence.
func pureScalarSourceDigest(
	c *context,
	p Package,
	fn *ssa.Function,
	byName map[string]fileDigest,
	srcCache map[string][]byte,
) (string, bool) {
	if fn == nil || p == nil || p.Types == nil || p.TypesInfo == nil || p.SSA == nil {
		return "", false
	}
	if fn.LinkName != "" || fn.ExportName != "" || fn.CallKind() != ssa.CallGo ||
		!consumerScalarSignature(fn.Signature) || !consumerScalarBody(fn) {
		return "", false
	}
	fd, ok := fn.Syntax().(*ast.FuncDecl)
	if !ok || fd == nil || fd.Body == nil || fd.Type.TypeParams != nil {
		return "", false
	}
	if !scalarSourceCandidate(fd.Body, p.TypesInfo) {
		return "", false
	}
	// Reject any identifier bound outside the function's own scope and universe
	// builtins (e.g. package-level constants, variables, named types, imports).
	selfContained := true
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		if !selfContained {
			return false
		}
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		obj := p.TypesInfo.Uses[id]
		if obj == nil {
			return true
		}
		if obj.Pkg() == nil {
			return true
		}
		if v, ok := obj.(*types.Var); ok && v.Parent() != nil && v.Parent() != p.Types.Scope() {
			return true
		}
		selfContained = false
		return false
	})
	if !selfContained {
		return "", false
	}
	tf := p.SSA.Prog.Fset.File(fd.Body.Pos())
	if tf == nil {
		return "", false
	}
	digest, ok := byName[tf.Name()]
	if !ok {
		return "", false
	}
	src, loaded := srcCache[tf.Name()]
	if !loaded {
		if ov, ok := c.buildConf.Overlay[tf.Name()]; ok {
			src = ov
		} else {
			var err error
			src, err = os.ReadFile(tf.Name())
			if err != nil {
				return "", false
			}
		}
		if tf.Size() != len(src) || digestBytes(src) != digest.ContentHash {
			return "", false
		}
		srcCache[tf.Name()] = src
	}
	start, end := tf.Offset(fd.Body.Lbrace)+1, tf.Offset(fd.Body.Rbrace)
	if start < 0 || end > len(src) || start > end {
		return "", false
	}
	body := src[start:end]
	if bytes.Contains(body, []byte("//")) || bytes.Contains(body, []byte("/*")) {
		return "", false
	}
	return "scalar-src:" + frontendDigest(body), true
}

func collectSSAPackageFunctions(ssaPkg *ssa.Package, extraMethods []*ssa.Function) []*ssa.Function {
	seen := make(map[*ssa.Function]bool)
	var out []*ssa.Function
	var add func(fn *ssa.Function)
	add = func(fn *ssa.Function) {
		if fn == nil || seen[fn] {
			return
		}
		seen[fn] = true
		out = append(out, fn)
		for _, anon := range fn.AnonFuncs {
			add(anon)
		}
	}
	for _, member := range ssaPkg.Members {
		switch m := member.(type) {
		case *ssa.Function:
			add(m)
		case *ssa.Type:
			if !types.IsInterface(m.Type()) {
				for _, mset := range []*types.MethodSet{
					ssaPkg.Prog.MethodSets.MethodSet(m.Type()),
					ssaPkg.Prog.MethodSets.MethodSet(types.NewPointer(m.Type())),
				} {
					for i := 0; i < mset.Len(); i++ {
						if fn := ssaPkg.Prog.MethodValue(mset.At(i)); fn != nil && fn.Pkg == ssaPkg {
							add(fn)
						}
					}
				}
			}
		}
	}
	for _, fn := range extraMethods {
		if fn != nil && (fn.Pkg == ssaPkg || frontcache.Owner(fn) == ssaPkg.Pkg) {
			add(fn)
		}
	}
	return out
}

// computeExportContract builds p's SSA and runs isolated caller-tracking and
// escape analysis against p's already-resolved dependencies to compute a sound
// post-analysis export contract (SurfaceLocal + per-symbol escape/inline digests).
// Downstream consumers whose consumed contract is unchanged skip SSA and LLVM.
func (f *frontendCache) computeExportContract(p Package, input, local string) consumerContractResult {
	fallback := consumerContractResult{SurfaceLocal: local}
	c := f.ctx
	if p == nil || p.Types == nil || !p.Types.Complete() || hasUnsupportedContractDirectives(p) {
		return fallback
	}
	if f.uncacheable[p] || c.packageCacheDisabled(p.ID) {
		return fallback
	}
	if hasGenericFuncDecl(p) {
		// Packages with generic declarations stay on the baseline raw-file
		// scalar path so generic bodies and their file-scope bindings never
		// rely on handwritten equivalence hashing.
		return f.consumerScalarContract(p, input, local)
	}
	apiDigest := frontendTypeAPIDigest(p.Types)
	if apiDigest == "" {
		return fallback
	}

	// Build p's SSA if not already built. Marking f.built[p.SSA]=true avoids
	// rebuilding it later in prepare().
	if !f.built[p.SSA] {
		buildSSAPkgs(c, []ssaBuildEntry{{id: p.ID, pkg: p.SSA, syntax: p.Syntax}})
		f.built[p.SSA] = true
	}

	// Gather transitive effective dependencies of p in dependency order.
	cacheRoot := c.ensureCacheManager().root
	var deps []Package
	seenDeps := map[string]bool{p.ID: true}
	var walkDeps func(cur Package)
	walkDeps = func(cur Package) {
		for _, dep := range effectiveDependencies(cur) {
			if seenDeps[dep.ID] {
				continue
			}
			seenDeps[dep.ID] = true
			loaded := c.pkgByID[dep.ID]
			if loaded == nil {
				continue
			}
			walkDeps(loaded)
			deps = append(deps, loaded)
		}
	}
	walkDeps(p)

	// Ensure every dependency (including any AltPkg) is either cached (.llgoex)
	// or built from source.
	depSSAsOf := func(dep Package) []*ssa.Package {
		var list []*ssa.Package
		if dep.SSA != nil {
			list = append(list, dep.SSA)
		}
		if dep.AltPkg != nil && dep.AltPkg.Types != nil {
			if altSSA := c.progSSA.Package(dep.AltPkg.Types); altSSA != nil && altSSA != dep.SSA {
				list = append(list, altSSA)
			}
		}
		return list
	}
	var toBuild []ssaBuildEntry
	for _, dep := range deps {
		ssas := depSSAsOf(dep)
		if len(ssas) == 0 {
			continue
		}
		allBuilt := true
		for _, s := range ssas {
			if !f.built[s] {
				allBuilt = false
				break
			}
		}
		if allBuilt {
			continue
		}
		if f.records[dep.ID] == nil && dep.Name != "main" && !c.packageCacheDisabled(dep.ID) {
			if key := f.keys[dep.ID]; key != "" {
				if rec := f.loadByKey(cacheRoot, key); rec != nil {
					f.records[dep.ID] = rec
				}
			}
		}
		if f.records[dep.ID] != nil {
			continue
		}
		if c.dedup.IsExported(dep.ID) {
			// Source required for an uncached dependency; let normal retry handle it.
			return fallback
		}
		if dep.SSA != nil && !f.built[dep.SSA] {
			toBuild = append(toBuild, ssaBuildEntry{id: dep.ID, pkg: dep.SSA, syntax: dep.Syntax})
		}
		if dep.AltPkg != nil && dep.AltPkg.Types != nil {
			if altSSA := c.progSSA.Package(dep.AltPkg.Types); altSSA != nil && altSSA != dep.SSA && !f.built[altSSA] {
				toBuild = append(toBuild, ssaBuildEntry{id: dep.AltPkg.ID, pkg: altSSA, syntax: dep.AltPkg.Syntax})
			}
		}
	}
	if len(toBuild) > 0 {
		buildSSAPkgs(c, toBuild)
		for _, entry := range toBuild {
			f.built[entry.pkg] = true
		}
	}

	// Collect p's own functions and check for unsupported linkname/export/callkind
	// or unbuilt generic instantiations from exported dependencies.
	ct := cl.NewCallerTracking()
	var depRuntimeTypes []types.Type
	for _, dep := range deps {
		if dep.SSA == nil || f.built[dep.SSA] {
			continue
		}
		rec := f.records[dep.ID]
		if rec == nil {
			continue
		}
		if cached, ok := f.runtimeTypes[rec]; ok {
			depRuntimeTypes = append(depRuntimeTypes, cached...)
			continue
		}
		start := len(depRuntimeTypes)
		importer := &frontcache.TypeImporter{Graph: &rec.Types, Packages: f.packages, Existing: f.types, Position: f.position}
		for _, ref := range rec.RuntimeTypes {
			typ, err := importer.Import(ref)
			if err != nil {
				return fallback
			}
			depRuntimeTypes = append(depRuntimeTypes, typ)
		}
		if f.runtimeTypes == nil {
			f.runtimeTypes = make(map[*frontendExport][]types.Type)
		}
		f.runtimeTypes[rec] = slices.Clone(depRuntimeTypes[start:])
	}

	var depSSAPkgs []*ssa.Package
	for _, dep := range deps {
		depSSAPkgs = append(depSSAPkgs, depSSAsOf(dep)...)
	}
	allSSAPkgs := append(slices.Clone(depSSAPkgs), p.SSA)
	matMethods := ct.MaterializeFrontendMethods(allSSAPkgs, depRuntimeTypes)
	pFuncs := collectSSAPackageFunctions(p.SSA, matMethods[p.SSA])

	// Fail closed on linkname/exportname/non-Go call kinds or unbuilt generics.
	calledDepFuncs := make(map[*ssa.Function]bool)
	var runtimeTypeSet map[string]bool
	for _, fn := range pFuncs {
		if fn.LinkName != "" || fn.ExportName != "" || fn.CallKind() != ssa.CallGo {
			return fallback
		}
		for _, block := range fn.Blocks {
			for _, ins := range block.Instrs {
				if mi, ok := ins.(*ssa.MakeInterface); ok && mi.X != nil {
					if runtimeTypeSet == nil {
						runtimeTypeSet = make(map[string]bool)
					}
					runtimeTypeSet[types.TypeString(mi.X.Type(), contractTypeQualifier)] = true
				}
				for _, op := range ins.Operands(nil) {
					if op == nil || *op == nil {
						continue
					}
					ref, ok := (*op).(*ssa.Function)
					if !ok || ref == nil {
						continue
					}
					if ref.Origin() != nil && len(ref.Blocks) == 0 {
						return fallback
					}
					if ref.Pkg != nil && ref.Pkg != p.SSA {
						calledDepFuncs[ref] = true
					}
				}
			}
		}
	}

	// Build lookup map for opaque dependency functions by frontcache.FunctionID.
	imports := make(map[*ssa.Function]goescape.Summary)
	importKeys := make(map[*ssa.Function]string)
	opaquePkgs := make(map[*ssa.Package]bool)

	depFnIndex := make(map[*ssa.Package]map[string]*ssa.Function)
	indexDepPkg := func(ssaPkg *ssa.Package) map[string]*ssa.Function {
		if idx, ok := depFnIndex[ssaPkg]; ok {
			return idx
		}
		idx := make(map[string]*ssa.Function)
		for _, fn := range collectSSAPackageFunctions(ssaPkg, matMethods[ssaPkg]) {
			if id := f.functionID(fn); id != "" {
				idx[id] = fn
			}
		}
		depFnIndex[ssaPkg] = idx
		return idx
	}

	for _, dep := range deps {
		for _, ssaPkg := range depSSAsOf(dep) {
			if pf := f.preFacts[ssaPkg]; pf != nil {
				ct.ImportFrontendFacts(ssaPkg, pf)
				for fn, sum := range f.preSummaries[ssaPkg] {
					imports[fn] = sum
				}
				for fn, key := range f.preImportKeys[ssaPkg] {
					if key != "" {
						importKeys[fn] = key
					}
				}
				opaquePkgs[ssaPkg] = true
				continue
			}
			if !f.built[ssaPkg] {
				rec := f.records[dep.ID]
				if rec == nil {
					return fallback
				}
				idx := indexDepPkg(ssaPkg)
				facts := make(map[*ssa.Function]cl.FrontendFacts, len(rec.Functions))
				for _, item := range rec.Functions {
					fn := idx[item.ID]
					if fn == nil {
						continue
					}
					facts[fn] = item.Facts
					if item.Escape != nil && goescape.ValidSummary(fn, *item.Escape) {
						imports[fn] = *item.Escape
						if item.CacheKey != "" {
							importKeys[fn] = item.CacheKey
						}
					}
				}
				// Every referenced function in an opaque dependency must have facts.
				for ref := range calledDepFuncs {
					if ref.Pkg == ssaPkg {
						if _, found := facts[ref]; !found {
							return fallback
						}
					}
				}
				ct.ImportFrontendFacts(ssaPkg, facts)
				opaquePkgs[ssaPkg] = true
			}
		}
	}
	for fn, sum := range f.preFuncSummaries {
		if _, exists := imports[fn]; !exists && fn.Pkg != p.SSA {
			imports[fn] = sum
			if key := f.preFuncImportKeys[fn]; key != "" {
				importKeys[fn] = key
			}
		}
	}

	// Register a stable body key for p so the isolated escape solve shares the
	// same goescape cache entries with prepareEscapeAnalysis later in the build.
	if p.Types != nil && input != "" {
		uniqueTypes := true
		for _, other := range c.pkgByID {
			if other != p && (other.Types == p.Types || (other.AltPkg != nil && other.AltPkg.Types == p.Types)) {
				uniqueTypes = false
				break
			}
		}
		if uniqueTypes {
			if f.preEscapeKeys == nil {
				f.preEscapeKeys = make(map[*types.Package]string)
			}
			f.preEscapeKeys[p.Types] = "pre:" + input
		}
	}
	bodyKey := func(fn *ssa.Function) string {
		if fn.Origin() != nil {
			return ""
		}
		for fn != nil {
			if fn.Pkg != nil {
				return f.preEscapeKeys[fn.Pkg.Pkg]
			}
			fn = fn.Parent()
		}
		return ""
	}

	ct.Precompute(allSSAPkgs)
	escapeRes := f.runIsolatedEscape(pFuncs, imports, importKeys, opaquePkgs, c.preEscapeCache(bodyKey))
	if escapeRes == nil {
		return fallback
	}

	// Record p's facts and summaries for O(N) reuse by downstream dirty packages.
	pFacts := make(map[*ssa.Function]cl.FrontendFacts, len(pFuncs))
	pSummaries := make(map[*ssa.Function]goescape.Summary, len(pFuncs))
	pImportKeys := make(map[*ssa.Function]string, len(pFuncs))
	for _, fn := range pFuncs {
		pFacts[fn] = ct.ExportFrontendFacts(p.SSA, fn)
		if sum, ok := escapeRes.Summary(fn); ok && goescape.ValidSummary(fn, sum) {
			pSummaries[fn] = sum
			if key := escapeRes.ComponentKey(fn); key != "" {
				pImportKeys[fn] = key
			}
		}
	}
	if f.preFacts == nil {
		f.preFacts = make(map[*ssa.Package]map[*ssa.Function]cl.FrontendFacts)
	}
	if f.preSummaries == nil {
		f.preSummaries = make(map[*ssa.Package]map[*ssa.Function]goescape.Summary)
	}
	if f.preImportKeys == nil {
		f.preImportKeys = make(map[*ssa.Package]map[*ssa.Function]string)
	}
	f.preFacts[p.SSA] = pFacts
	f.preSummaries[p.SSA] = pSummaries
	f.preImportKeys[p.SSA] = pImportKeys
	if f.preFuncSummaries == nil {
		f.preFuncSummaries = make(map[*ssa.Function]goescape.Summary)
	}
	if f.preFuncImportKeys == nil {
		f.preFuncImportKeys = make(map[*ssa.Function]string)
	}
	for fn := range ssautil.AllFunctions(c.progSSA) {
		if fn.Pkg == nil || fn.Pkg == p.SSA || opaquePkgs[fn.Pkg] {
			continue
		}
		if sum, ok := escapeRes.Summary(fn); ok && goescape.ValidSummary(fn, sum) {
			f.preFuncSummaries[fn] = sum
			if key := escapeRes.ComponentKey(fn); key != "" {
				f.preFuncImportKeys[fn] = key
			}
		}
	}

	// Assemble canonical SurfaceLocal, Symbols, and InlineBodies.
	crossInline := f.crossPackageInliningEnabled()
	bodyBudget, _, _ := cl.FrontendInlinePolicy()

	var byName map[string]fileDigest
	var srcCache map[string][]byte
	if crossInline && p.cachedPkgInputs != nil {
		byName = make(map[string]fileDigest, len(p.cachedPkgInputs.GoFiles))
		for _, fd := range p.cachedPkgInputs.GoFiles {
			byName[fd.Path] = fd
		}
		srcCache = make(map[string][]byte)
	}

	sort.Slice(pFuncs, func(i, j int) bool {
		return contractSurfaceFuncID(pFuncs[i], f.functionID(pFuncs[i])) < contractSurfaceFuncID(pFuncs[j], f.functionID(pFuncs[j]))
	})

	var surfaceBuf bytes.Buffer
	fmt.Fprintf(&surfaceBuf, "export-contract-v4\x00%s\x00inline=%v\x00%s\x00%s\x00%s\x00api=%s\n",
		f.manifestTemplate().Fingerprint(), crossInline, p.ID, p.PkgPath, p.Name, apiDigest)
	if len(runtimeTypeSet) > 0 {
		rtypes := make([]string, 0, len(runtimeTypeSet))
		for rt := range runtimeTypeSet {
			rtypes = append(rtypes, rt)
		}
		sort.Strings(rtypes)
		for _, rt := range rtypes {
			fmt.Fprintf(&surfaceBuf, "rt=%s\n", rt)
		}
	}

	var symbols map[string]string
	var inlineBodies map[string]string
	for _, fn := range pFuncs {
		if fn.Parent() != nil {
			continue
		}
		id := f.functionID(fn)
		if id == "" {
			return fallback
		}
		fi := pFacts[fn]
		sum, hasSum := pSummaries[fn]
		cid := contractSymbolID(p.ID, fn)
		if cid != "" {
			// Non-inline caller/recover facts stay in SurfaceLocal so indirect
			// and interface-dispatched propagation stays 100% sound.
			fmt.Fprintf(&surfaceBuf, "cf=%s|%v|%v|%v|%v|%v\n",
				id, fi.CallerBase, fi.CallerFrame, fi.RecoverPanicSite, fi.UsesRecover, fi.RecoverScope)

			isInlineable := crossInline && !fn.NoInline && fi.InlineCost <= bodyBudget && !fi.CallerFrame && !fi.UsesRecover
			inlineCost := 0
			if crossInline {
				inlineCost = fi.InlineCost
			}
			sumJSON, _ := json.Marshal(sum)
			symPayload := fmt.Sprintf("sym=%s|hasSum=%v|sum=%s|inl=%v|cost=%d",
				cid, hasSum, sumJSON, isInlineable, inlineCost)
			if symbols == nil {
				symbols = make(map[string]string)
			}
			symbols[cid] = frontendDigest([]byte(symPayload))

			if isInlineable {
				if inlineBodies == nil {
					inlineBodies = make(map[string]string)
				}
				if d, ok := pureScalarSourceDigest(c, p, fn, byName, srcCache); ok {
					inlineBodies[cid] = d
				} else {
					// Without a shared producer/consumer body encoding, inline
					// consumers invalidate conservatively on any source change.
					inlineBodies[cid] = "src:" + local
				}
			}
			continue
		}
		// Package initializers and methods without a per-symbol ID (e.g.
		// unexported methods or methods on function-local types) remain in SurfaceLocal.
		if fn.Name() == "init" || strings.HasPrefix(fn.Name(), "init#") || fn.Signature.Recv() != nil {
			if crossInline && ast.IsExported(fn.Name()) && !fn.NoInline && fi.InlineCost <= bodyBudget && !fi.CallerFrame && !fi.UsesRecover {
				// Exported inlineable method without a per-symbol ID (e.g. on a
				// function-local type): fall back conservatively to full source.
				return fallback
			}
			sumJSON, _ := json.Marshal(sum)
			sid := contractSurfaceFuncID(fn, id)
			fmt.Fprintf(&surfaceBuf, "sf=%s|%v|%v|%v|%v|%v|hasSum=%v|sum=%s\n",
				sid, fi.CallerBase, fi.CallerFrame, fi.RecoverPanicSite, fi.UsesRecover, fi.RecoverScope, hasSum, sumJSON)
		}
	}

	res := consumerContractResult{
		SurfaceLocal: "export-contract-v4:" + frontendDigest(surfaceBuf.Bytes()),
		Symbols:      symbols,
		InlineBodies: inlineBodies,
	}
	f.storeConsumerContract(input, res)
	return res
}

func (f *frontendCache) runIsolatedEscape(
	roots []*ssa.Function,
	imports map[*ssa.Function]goescape.Summary,
	importKeys map[*ssa.Function]string,
	opaquePkgs map[*ssa.Package]bool,
	cache *goescape.Cache,
) *goescape.Result {
	c := f.ctx
	var patchPkgs map[string]*ssa.Package
	var patchTypes map[string]*types.Package
	if len(c.patches) > 0 {
		patchPkgs = make(map[string]*ssa.Package, len(c.patches))
		patchTypes = make(map[string]*types.Package, len(c.patches))
		for path, patch := range c.patches {
			if patch.Alt != nil {
				patchPkgs[path] = patch.Alt
			}
			if patch.Types != nil {
				patchTypes[path] = patch.Types
			}
		}
	}
	var typeCtx *types.Context
	var gcRoots bool
	var runtimePkg *types.Package
	var linkname func(string) (string, bool)
	if c.prog != nil {
		typeCtx = c.prog.TypeContext()
		gcRoots = c.prog.GCRootsEnabled()
		runtimePkg = c.prog.RuntimePkg()
		linkname = c.prog.Linkname
	}
	return ssaopt.PrepareEscapeAnalysis(c.progSSA, ssaopt.EscapeConfig{
		TypeCtx:         typeCtx,
		GCRoots:         gcRoots,
		PreloadedSyntax: true,
		RuntimePkg:      runtimePkg,
		Patches:         patchPkgs,
		PatchTypes:      patchTypes,
		Cache:           cache,
		Imports:         imports,
		ImportKeys:      importKeys,
		OpaquePkgs:      opaquePkgs,
		Roots:           roots,
		Linkname:        linkname,
	})
}

type consumerCalleeCert struct {
	Version int      `json:"version"`
	Base    string   `json:"base"`
	Callees []string `json:"callees"`
}

func (f *frontendCache) loadCalleeSet(baseKey string) ([]string, bool) {
	if baseKey == "" {
		return nil, false
	}
	path := filepath.Join(f.ctx.ensureCacheManager().root, "frontend", "callees-"+baseKey)
	data, err := os.ReadFile(path)
	if err != nil || len(data) <= 64 {
		return nil, false
	}
	payload := data[:len(data)-64]
	if string(data[len(data)-64:]) != frontendDigest(append([]byte(baseKey), payload...)) {
		return nil, false
	}
	var cert consumerCalleeCert
	if json.Unmarshal(payload, &cert) != nil || cert.Version != frontendExportVersion || cert.Base != baseKey {
		return nil, false
	}
	return cert.Callees, true
}

func (f *frontendCache) storeCalleeSet(baseKey string, callees []string) {
	if baseKey == "" {
		return
	}
	sorted := slices.Clone(callees)
	sort.Strings(sorted)
	sorted = slices.Compact(sorted)
	cert := consumerCalleeCert{
		Version: frontendExportVersion,
		Base:    baseKey,
		Callees: sorted,
	}
	payload, err := json.Marshal(cert)
	if err != nil {
		return
	}
	raw := append(payload, frontendDigest(append([]byte(baseKey), payload...))...)
	path := filepath.Join(f.ctx.ensureCacheManager().root, "frontend", "callees-"+baseKey)
	_ = writeFileAtomicBytes(path, raw)
}

func (f *frontendCache) inlineOverlayDigest(baseKey string, callees []string) string {
	if len(callees) == 0 {
		return ""
	}
	var b bytes.Buffer
	b.WriteString(baseKey)
	for _, cid := range callees {
		b.WriteByte('\x00')
		b.WriteString(cid)
		b.WriteByte('=')
		b.WriteString(f.symbolContracts[cid])
		b.WriteByte('|')
		b.WriteString(f.inlineBodies[cid])
	}
	return frontendDigest(b.Bytes())
}

// collectPackageInlineCallees computes the sound set of local dependency
// contract symbol IDs that pkg may observe (via static calls, function/method
// values, synthetic wrappers, generic instantiations, transitive inlineable
// calls within depth+1 when cross-package inlining is enabled, or
// intra-procedural devirtualization).
// Returns ok=false if any required transitive callee body is unavailable.
func (f *frontendCache) collectPackageInlineCallees(pkg Package) ([]string, bool) {
	if pkg == nil || pkg.SSA == nil || !f.built[pkg.SSA] {
		return nil, false
	}
	crossInline := f.crossPackageInliningEnabled()
	bodyBudget, _, depth := cl.FrontendInlinePolicy()
	maxDepth := depth + 1
	costs := make(map[string]int)
	leafBodies := make(map[string]bool)
	for _, record := range f.records {
		for _, fn := range record.Functions {
			costs[fn.ID] = fn.Facts.InlineCost
			if fn.Body != "" {
				leafBodies[fn.ID] = true
			}
		}
	}

	callees := make(map[string]bool)
	visited := make(map[*ssa.Function]int) // fn -> shallowest visited depth
	var walk func(fn *ssa.Function, level int) bool
	visitCallee := func(callee *ssa.Function, level int) bool {
		if callee == nil {
			return true
		}
		target := cl.ResolveInlineTarget(callee, f.ctx.patches)
		if target == nil {
			// ResolveInlineTarget returns nil for //go:noinline or non-inlineable
			// functions; we still must record the callee's symbol contract
			// (e.g. escape summary) on pkg.
			target = callee
		}
		// Package initializers are already covered by SurfaceLocal and are
		// never inlined across packages.
		if target.Synthetic == "package initializer" {
			return true
		}
		// Walk synthetic wrappers ($bound, $thunk, promoted wrappers) at the
		// same level so we discover the underlying dependency symbol they call.
		// Under cross-package inlining, any synthetic wrapper owned by a
		// contracted local dependency invalidates conservatively.
		if target.Pkg == nil || target.Synthetic != "" {
			if target.Pkg != nil {
				if owner := f.owners[target.Pkg]; owner != nil && owner != pkg && len(f.pkgInlineIDs[owner.ID]) > 0 {
					if crossInline || len(target.Blocks) == 0 {
						return false
					}
				}
			}
			if len(target.Blocks) > 0 {
				return walk(target, level)
			}
			return true
		}
		// Generic instantiations are lowered into callers; walk their bodies
		// at the same level so symbols they call are recorded on pkg.
		if target.Origin() != nil {
			if len(target.Blocks) == 0 {
				return false
			}
			return walk(target, level)
		}
		owner := f.owners[target.Pkg]
		if owner == nil || owner == pkg {
			return true
		}
		// Only packages that own or transitively reach per-symbol contracts
		// (f.pkgInlineIDs) can hide body/escape changes from pkg's baseKey;
		// all other packages already contribute full source digests.
		if len(f.pkgInlineIDs[owner.ID]) == 0 {
			return true
		}
		if owner.AltPkg != nil {
			// Patched package reaching a per-symbol contract: fail closed.
			return false
		}
		if owner.Module != nil && moduleVersion(owner.Module) == "" {
			if cid := contractSymbolID(owner.ID, target); cid != "" {
				callees[cid] = true
			} else if cid := contractFuncID(owner.ID, target); cid != "" {
				callees[cid] = true
			}
		}
		if !crossInline || level >= maxDepth || target.NoInline {
			return true
		}
		// Only walk transitively into functions that ResolveInlineTarget admits.
		if cl.ResolveInlineTarget(callee, f.ctx.patches) == nil {
			return true
		}
		// Bodyless Go declarations (e.g. assembly stubs) can never be inlined.
		if decl, ok := target.Syntax().(*ast.FuncDecl); ok && decl.Body == nil {
			return true
		}
		tid := f.functionID(target)
		canInline := false
		if len(target.Blocks) > 0 {
			canInline = !target.NoInline && cl.FrontendBodyFitsInlineBudget(target)
		} else if cost, ok := costs[tid]; ok {
			canInline = cost <= bodyBudget
		} else if target.Pkg.BuildFunction(target) {
			canInline = !target.NoInline && cl.FrontendBodyFitsInlineBudget(target)
		} else {
			// Cannot prove whether target can inline or reach local symbols.
			return false
		}
		if !canInline {
			return true
		}
		if len(target.Blocks) == 0 {
			if leafBodies[tid] {
				// Exported leaf bodies contain no calls.
				return true
			}
			if !target.Pkg.BuildFunction(target) {
				return false
			}
		}
		return walk(target, level+1)
	}
	walk = func(fn *ssa.Function, level int) bool {
		if fn == nil || level > maxDepth {
			return true
		}
		if prev, seen := visited[fn]; seen && prev <= level {
			return true
		}
		visited[fn] = level

		// Over-approximate intra-procedural Tier-1 devirtualization: collect
		// concrete types boxed via MakeInterface in this function, then match
		// against any interface invoke method names in this function.
		var boxed []types.Type
		var invokedNames []string
		for _, block := range fn.Blocks {
			for _, ins := range block.Instrs {
				if mi, ok := ins.(*ssa.MakeInterface); ok && mi.X != nil {
					boxed = append(boxed, mi.X.Type())
				}
				if call, ok := ins.(ssa.CallInstruction); ok {
					common := call.Common()
					if common.IsInvoke() && common.Method != nil {
						invokedNames = append(invokedNames, common.Method.Name())
					} else if !visitCallee(common.StaticCallee(), level) {
						return false
					}
				}
				// Capture function/method values, MakeClosure targets, and
				// synthetic wrappers referenced as instruction operands.
				for _, op := range ins.Operands(nil) {
					if op == nil || *op == nil {
						continue
					}
					if ref, ok := (*op).(*ssa.Function); ok && ref != nil {
						if !visitCallee(ref, level) {
							return false
						}
					}
				}
			}
		}
		if len(boxed) > 0 && len(invokedNames) > 0 {
			lookupPkg := pkg.Types
			if fn.Pkg != nil && fn.Pkg.Pkg != nil {
				lookupPkg = fn.Pkg.Pkg
			}
			for _, concrete := range boxed {
				mset := f.ctx.progSSA.MethodSets.MethodSet(concrete)
				for _, name := range invokedNames {
					sel := mset.Lookup(lookupPkg, name)
					if sel == nil {
						sel = mset.Lookup(nil, name)
					}
					if sel == nil {
						continue
					}
					if !visitCallee(f.ctx.progSSA.MethodValue(sel), level) {
						return false
					}
				}
			}
		}
		for _, anon := range fn.AnonFuncs {
			if !walk(anon, level) {
				return false
			}
		}
		return true
	}

	for _, fn := range f.functions {
		if f.owners[f.functionPackage(fn)] == pkg && len(fn.Blocks) > 0 {
			if !walk(fn, 0) {
				return nil, false
			}
		}
	}
	for fn := range f.instances {
		if f.owners[f.functionPackage(fn)] == pkg && len(fn.Blocks) > 0 {
			if !walk(fn, 0) {
				return nil, false
			}
		}
	}
	out := make([]string, 0, len(callees))
	for cid := range callees {
		out = append(out, cid)
	}
	sort.Strings(out)
	return out, true
}

// captureConsumerCallees records per-symbol callee certificates for source-built
// packages that depend on local packages with per-symbol contracts, and projects
// their frontend keys to match the exact warm-build lookup key.
func (f *frontendCache) captureConsumerCallees() {
	if len(f.depInlineAll) == 0 {
		return
	}
	for _, pkg := range f.orderedPackages() {
		if pkg.Name == "main" || pkg.AltPkg != nil || !f.built[pkg.SSA] || f.uncacheable[pkg] {
			continue
		}
		baseKey := f.baseKeys[pkg.ID]
		if baseKey == "" || f.calleeCertHit[pkg.ID] || len(f.depInlineAll[pkg.ID]) == 0 {
			continue
		}
		callees, ok := f.collectPackageInlineCallees(pkg)
		if !ok {
			continue
		}
		f.storeCalleeSet(baseKey, callees)
		f.calleeCertHit[pkg.ID] = true
		oldKey := f.keys[pkg.ID]
		newKey := baseKey
		if overlay := f.inlineOverlayDigest(baseKey, callees); overlay != "" {
			newKey = frontendDigest([]byte(baseKey + "\x00inline:" + overlay))
		}
		f.keys[pkg.ID] = newKey
		if newKey != baseKey && f.consumerKeys[pkg.ID] == "" {
			hasSymbolContract := false
			for _, cid := range callees {
				if f.symbolContracts[cid] != "" {
					hasSymbolContract = true
					break
				}
			}
			if !hasSymbolContract {
				f.consumerKeys[pkg.ID] = baseKey
			}
		}
		if newKey != oldKey {
			if contract, ok := f.contracts[pkg.ID]; ok && contract.SurfaceLocal != "" && contract.SurfaceLocal != f.locals[pkg.ID] {
				f.storeConsumerContract(newKey, contract)
			}
		}
	}
}

// Avoid materializing calls, generic instantiations or closures just to
// discover that the implementation must keep its full input key.
func scalarSourceCandidate(body *ast.BlockStmt, info *types.Info) bool {
	if info == nil {
		return false
	}
	ok := true
	ast.Inspect(body, func(n ast.Node) bool {
		if !ok {
			return false
		}
		switch v := n.(type) {
		case nil, *ast.BlockStmt, *ast.ReturnStmt, *ast.IfStmt, *ast.SwitchStmt, *ast.CaseClause, *ast.AssignStmt, *ast.IncDecStmt, *ast.EmptyStmt,
			*ast.Ident, *ast.BasicLit, *ast.ParenExpr, *ast.BinaryExpr, *ast.UnaryExpr:
		case *ast.CallExpr:
			tv := info.Types[v.Fun]
			ok = tv.IsType() && consumerScalar(tv.Type)
		default:
			ok = false
		}
		return ok
	})
	return ok
}

func consumerScalar(t types.Type) bool {
	b, ok := t.Underlying().(*types.Basic)
	return ok && b.Info()&(types.IsInteger|types.IsBoolean) != 0
}

func consumerScalarSignature(s *types.Signature) bool {
	if (s.Recv() != nil && !consumerScalar(s.Recv().Type())) || s.Variadic() || s.TypeParams().Len() != 0 || s.RecvTypeParams().Len() != 0 || s.CallConv() != types.Go {
		return false
	}
	for _, tuple := range []*types.Tuple{s.Params(), s.Results()} {
		for i := 0; i < tuple.Len(); i++ {
			if !consumerScalar(tuple.At(i).Type()) {
				return false
			}
		}
	}
	return true
}

// This is a positive proof over the actual lowered SSA. Calls, memory, panics,
// closures, backedges and target-specific operations keep the full source key.
func consumerScalarBody(fn *ssa.Function) bool {
	if len(fn.Blocks) == 0 || fn.Recover != nil || len(fn.AnonFuncs) != 0 {
		return false
	}
	for _, block := range fn.Blocks {
		for _, succ := range block.Succs {
			if succ.Dominates(block) {
				return false
			}
		}
		for _, ins := range block.Instrs {
			switch v := ins.(type) {
			case *ssa.DebugRef:
				continue
			case *ssa.BinOp:
				switch v.Op {
				case token.ADD, token.SUB, token.MUL, token.AND, token.OR, token.XOR, token.AND_NOT,
					token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ:
				default:
					return false
				}
			case *ssa.UnOp:
				if v.Op != token.NOT && v.Op != token.SUB && v.Op != token.XOR {
					return false
				}
			case *ssa.Phi, *ssa.Convert, *ssa.ChangeType, *ssa.If, *ssa.Jump, *ssa.Return:
			default:
				return false
			}
			for _, op := range ins.Operands(nil) {
				if op == nil || *op == nil || !consumerScalar((*op).Type()) {
					return false
				}
			}
			if v, ok := ins.(ssa.Value); ok && !consumerScalar(v.Type()) {
				return false
			}
		}
	}
	return true
}
