package governance

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("unable to locate caller path")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// isHTTPRequestParam checks whether an AST parameter type is `*http.Request` (or `*Request`).
func isHTTPRequestParam(expr ast.Expr) bool {
	star, ok := expr.(*ast.StarExpr)
	if !ok {
		return false
	}
	switch t := star.X.(type) {
	case *ast.SelectorExpr:
		id, ok := t.X.(*ast.Ident)
		return ok && id.Name == "http" && t.Sel.Name == "Request"
	case *ast.Ident:
		return t.Name == "Request"
	default:
		return false
	}
}

// requestParamNames returns all parameter identifiers typed as `*http.Request` in a function signature.
func requestParamNames(params *ast.FieldList) map[string]bool {
	if params == nil {
		return nil
	}
	out := map[string]bool{}
	for _, f := range params.List {
		if !isHTTPRequestParam(f.Type) {
			continue
		}
		for _, name := range f.Names {
			if name.Name != "" && name.Name != "_" {
				out[name.Name] = true
			}
		}
	}
	return out
}

// isReqContextCall reports whether call is `<reqName>.Context()`.
func isReqContextCall(call *ast.CallExpr, reqNames map[string]bool) bool {
	sel, ok := call.Fun.(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Context" || len(call.Args) != 0 {
		return false
	}
	id, ok := sel.X.(*ast.Ident)
	return ok && reqNames[id.Name]
}

// findRequestContextViolationsInFile parses Go source and reports EVERY `<req>.Context()` call
// inside HTTP handlers unless allowLine returns true for that exact expression.
func findRequestContextViolationsInFile(
	filename string,
	src any,
	allowExpr func(fset *token.FileSet, parent ast.Node, call *ast.CallExpr, enclosingFunc string) bool,
) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}

	var violations []string
	walkBody := func(body *ast.BlockStmt, reqNames map[string]bool, enclosing string) {
		if body == nil || len(reqNames) == 0 {
			return
		}
		var parentStack []ast.Node
		ast.Inspect(body, func(n ast.Node) bool {
			if n == nil {
				if len(parentStack) > 0 {
					parentStack = parentStack[:len(parentStack)-1]
				}
				return false
			}
			var parent ast.Node
			if len(parentStack) > 0 {
				parent = parentStack[len(parentStack)-1]
			}
			parentStack = append(parentStack, n)

			if call, ok := n.(*ast.CallExpr); ok && isReqContextCall(call, reqNames) {
				if allowExpr == nil || !allowExpr(fset, parent, call, enclosing) {
					pos := fset.Position(call.Pos())
					violations = append(violations, fmt.Sprintf(
						"%s:%d: forbidden HTTP request context (<req>.Context()) inside %s — server/plugin operations MUST detach from client HTTP lifecycle",
						pos.Filename, pos.Line, enclosing,
					))
				}
			}
			return true
		})
	}

	ast.Inspect(file, func(n ast.Node) bool {
		switch fn := n.(type) {
		case *ast.FuncDecl:
			if reqNames := requestParamNames(fn.Type.Params); len(reqNames) > 0 {
				walkBody(fn.Body, reqNames, "func "+fn.Name.Name)
			}
		case *ast.FuncLit:
			if reqNames := requestParamNames(fn.Type.Params); len(reqNames) > 0 {
				walkBody(fn.Body, reqNames, "http handler closure")
			}
		}
		return true
	})
	return violations, nil
}

// findSyncStartInStartRouteHandlers checks that no HTTP route matching "*start*" calls synchronous `.Start(`.
func findSyncStartInStartRouteHandlers(filename string, src any) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}
	// Map function/method names declared in this file so HandleFunc("/instances/start", p.handleStart)
	// is inspected just as strictly as inline closures.
	declBodies := make(map[string]*ast.BlockStmt)
	for _, decl := range file.Decls {
		if fn, ok := decl.(*ast.FuncDecl); ok && fn.Body != nil {
			declBodies[fn.Name.Name] = fn.Body
		}
	}

	var violations []string
	checkNodeForSyncStart := func(node ast.Node, route string) {
		ast.Inspect(node, func(inner ast.Node) bool {
			ic, ok := inner.(*ast.CallExpr)
			if !ok {
				return true
			}
			if isel, ok := ic.Fun.(*ast.SelectorExpr); ok && isel.Sel.Name == "Start" {
				pos := fset.Position(ic.Pos())
				violations = append(violations, fmt.Sprintf(
					"%s:%d: route %q calls blocking synchronous .Start(...) directly — MUST call detached .StartAsync(...) so UI navigation never kills or hangs boot",
					pos.Filename, pos.Line, route,
				))
			}
			return true
		})
	}
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "HandleFunc" {
			return true
		}
		lit, ok := call.Args[0].(*ast.BasicLit)
		if !ok || lit.Kind != token.STRING {
			return true
		}
		route := strings.ToLower(strings.Trim(lit.Value, `"`))
		if !strings.Contains(route, "start") || strings.Contains(route, "oauth") {
			return true
		}
		checkNodeForSyncStart(call.Args[1], route)
		switch ref := call.Args[1].(type) {
		case *ast.Ident:
			if body := declBodies[ref.Name]; body != nil {
				checkNodeForSyncStart(body, route)
			}
		case *ast.SelectorExpr:
			if body := declBodies[ref.Sel.Name]; body != nil {
				checkNodeForSyncStart(body, route)
			}
		}
		return true
	})
	return violations, nil
}

// findCallerCtxCouplingInDetachedMethods verifies that critical cloud/lifecycle methods
// never derive their cloud execution timeout/cancel context from an incoming caller ctx parameter.
func findCallerCtxCouplingInDetachedMethods(filename string, src any, protectedMethods map[string]bool) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}
	var violations []string
	for _, decl := range file.Decls {
		fn, ok := decl.(*ast.FuncDecl)
		if !ok || fn.Body == nil || !protectedMethods[fn.Name.Name] {
			continue
		}
		// Find first context.Context parameter name if non-blank
		ctxParam := ""
		if fn.Type.Params != nil {
			for _, field := range fn.Type.Params.List {
				if sel, ok := field.Type.(*ast.SelectorExpr); ok {
					if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "context" && sel.Sel.Name == "Context" {
						if len(field.Names) > 0 && field.Names[0].Name != "_" {
							ctxParam = field.Names[0].Name
						}
					}
				}
			}
		}
		if ctxParam == "" {
			continue
		}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) == 0 {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok || pkg.Name != "context" {
				return true
			}
			if sel.Sel.Name == "WithTimeout" || sel.Sel.Name == "WithCancel" || sel.Sel.Name == "WithDeadline" {
				if argID, ok := call.Args[0].(*ast.Ident); ok && argID.Name == ctxParam {
					pos := fset.Position(call.Pos())
					violations = append(violations, fmt.Sprintf(
						"%s:%d: method %s derives context.%s from caller ctx %q — MUST derive from plugin lifecycleCtx or context.Background()",
						pos.Filename, pos.Line, fn.Name.Name, sel.Sel.Name, ctxParam,
					))
				}
			}
			return true
		})
	}
	return violations, nil
}

func TestStaticContract_PluginHandlersNeverUseRequestContext(t *testing.T) {
	root := repoRoot(t)
	pluginsDir := filepath.Join(root, "plugins")
	var allViolations []string

	err := filepath.WalkDir(pluginsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		v, pErr := findRequestContextViolationsInFile(path, nil, nil)
		if pErr != nil {
			return pErr
		}
		allViolations = append(allViolations, v...)

		vStart, sErr := findSyncStartInStartRouteHandlers(path, nil)
		if sErr != nil {
			return sErr
		}
		allViolations = append(allViolations, vStart...)

		vDetached, dErr := findCallerCtxCouplingInDetachedMethods(path, nil, map[string]bool{
			"stopOneInstance":     true,
			"runBuildAssets":      true,
			"runPullModelsAction": true,
		})
		if dErr != nil {
			return dErr
		}
		allViolations = append(allViolations, vDetached...)
		return nil
	})
	if err != nil {
		t.Fatalf("walk plugins dir failed: %v", err)
	}
	if len(allViolations) > 0 {
		t.Fatalf("STATIC LIFECYCLE CONTRACT VIOLATION(S) in plugins/:\n  - %s", strings.Join(allViolations, "\n  - "))
	}
}

func TestStaticContract_PluginHostRunnerDetachesLifecycleRoutesFromRequestContext(t *testing.T) {
	root := repoRoot(t)
	runnerPath := filepath.Join(root, "internal", "pluginhost", "runner.go")

	// Inside pluginhost/runner.go, r.Context() is ONLY allowed for:
	// 1. SSE/NDJSON event stream disconnect (`r.Context().Done()`), and
	// 2. HTTP reverse-proxy request cloning (`r.Clone(r.Context())`).
	// It is STRICTLY FORBIDDEN on /_plugin/start, /_plugin/stop, /_plugin/invoke!
	allowRunnerTransport := func(_ *token.FileSet, parent ast.Node, _ *ast.CallExpr, _ string) bool {
		switch p := parent.(type) {
		case *ast.SelectorExpr:
			return p.Sel.Name == "Done"
		case *ast.CallExpr:
			if sel, ok := p.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Clone" {
				return true
			}
		}
		return false
	}

	violations, err := findRequestContextViolationsInFile(runnerPath, nil, allowRunnerTransport)
	if err != nil {
		t.Fatalf("parse runner.go failed: %v", err)
	}
	if len(violations) > 0 {
		t.Fatalf("STATIC LIFECYCLE CONTRACT VIOLATION(S) in internal/pluginhost/runner.go:\n  - %s", strings.Join(violations, "\n  - "))
	}
}

func TestStaticContract_PluginUIFollowsAsyncStartAndCleanlinessRules(t *testing.T) {
	root := repoRoot(t)
	uiPath := filepath.Join(root, "plugins", "comfyui-colab", "assets", "ui", "index.html")
	raw, err := os.ReadFile(uiPath)
	if err != nil {
		t.Fatalf("read plugin UI failed: %v", err)
	}
	content := string(raw)

	mustContain := []struct {
		needle string
		reason string
	}{
		{"fmtInstanceState", "must map raw instance state strings to Chinese labels"},
		{"启动准备中...", "must disable Open ComfyUI button while instance is still starting"},
		{"instance.start_failed", "must subscribe to async backend startup failure events over WebSocket"},
		{"instances.updated", "must refresh instance state live from WebSocket broadcasts"},
		{"models.progress", "must subscribe to live per-model download progress updates over WebSocket"},
		{"model_downloads", "must render per-model download progress bars on running instance cards"},
		{"/instances/models/pull", "must support runtime on-demand model downloads for running instances"},
		{"追加下载模型", "must expose runtime model-download action button on running instance cards"},
		{"加载更多", "gallery must paginate smoothly instead of hard-capping outputs at 40"},
		{"ws.onclose", "must auto-reconnect WebSocket if connection drops"},
	}
	for _, req := range mustContain {
		if !strings.Contains(content, req.needle) {
			t.Errorf("plugin UI contract missing %q (%s)", req.needle, req.reason)
		}
	}

	mustForbid := []struct {
		needle string
		reason string
	}{
		{">${esc(it.state)}<", "raw English state pill must not be rendered directly"},
		{"@gmail.com", "Stranger's-Eye violation: personal email in public UI"},
		{"C:\\Users\\", "Stranger's-Eye violation: local Windows path in public UI"},
		{"E:\\", "Stranger's-Eye violation: local Windows drive path in public UI"},
	}
	for _, bad := range mustForbid {
		if strings.Contains(content, bad.needle) {
			t.Errorf("plugin UI contract forbids %q (%s)", bad.needle, bad.reason)
		}
	}
}

// TestStaticRulesSelfTest_MustCatchEverySyntheticCouplingViolation proves the AST scanner
// itself is 100% live and catches direct passing, renamed request params, variable aliasing,
// synchronous Start inside /instances/start, and caller ctx coupling inside stop/build.
func TestStaticRulesSelfTest_MustCatchEverySyntheticCouplingViolation(t *testing.T) {
	badDirectStart := `package bad
import "net/http"
func h(p any) {
	mux := http.NewServeMux()
	mux.HandleFunc("/instances/start", func(w http.ResponseWriter, r *http.Request) {
		_ = r.Context()
	})
}`
	if v, err := findRequestContextViolationsInFile("bad1.go", badDirectStart, nil); err != nil || len(v) != 1 {
		t.Fatalf("AST scanner FAILED to catch direct r.Context() violation: v=%v err=%v", v, err)
	}

	badRenamedAndAliased := `package bad
import "net/http"
func handler(w http.ResponseWriter, req *http.Request) {
	ctx := req.Context()
	_ = ctx
}`
	if v, err := findRequestContextViolationsInFile("bad2.go", badRenamedAndAliased, nil); err != nil || len(v) != 1 {
		t.Fatalf("AST scanner FAILED to catch renamed req.Context() alias violation: v=%v err=%v", v, err)
	}

	badSyncStart := `package bad
import ("context"; "net/http")
type S struct{}
func (S) Start(ctx context.Context) {}
func wire(p S) {
	mux := http.NewServeMux()
	mux.HandleFunc("/instances/start", func(w http.ResponseWriter, r *http.Request) {
		p.Start(context.Background())
	})
}`
	if v, err := findSyncStartInStartRouteHandlers("bad3.go", badSyncStart); err != nil || len(v) != 1 {
		t.Fatalf("AST scanner FAILED to catch blocking sync .Start() inside /instances/start: v=%v err=%v", v, err)
	}

	badNamedMethodSyncStart := `package bad
import ("context"; "net/http")
type S struct{}
func (S) Start(ctx context.Context) {}
func (p S) handleStart(w http.ResponseWriter, r *http.Request) {
	p.Start(context.Background())
}
func wire(p S) {
	mux := http.NewServeMux()
	mux.HandleFunc("/instances/start", p.handleStart)
}`
	if v, err := findSyncStartInStartRouteHandlers("bad3b.go", badNamedMethodSyncStart); err != nil || len(v) != 1 {
		t.Fatalf("AST scanner FAILED to catch blocking sync .Start() inside named method handler for /instances/start: v=%v err=%v", v, err)
	}

	badDetachedMethod := `package bad
import ("context"; "time")
func stopOneInstance(ctx context.Context) {
	c, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_ = c
}`
	if v, err := findCallerCtxCouplingInDetachedMethods("bad4.go", badDetachedMethod, map[string]bool{"stopOneInstance": true}); err != nil || len(v) != 1 {
		t.Fatalf("AST scanner FAILED to catch caller ctx coupling in stopOneInstance: v=%v err=%v", v, err)
	}

	badCappedGallery := `package bad
func handleOverview() {
	_ = comfyui.ListRecentOutputs(dir, 40)
}`
	if v, err := findHardCappedListRecentOutputs("bad5.go", badCappedGallery); err != nil || len(v) != 1 {
		t.Fatalf("AST scanner FAILED to catch hardcoded ListRecentOutputs(..., 40) cap: v=%v err=%v", v, err)
	}

	badBlockingBootstrap := `def main():
    f_models = pool.submit(pull_direct_models, direct_models, stage_root, 3)
    staged_models = f_models.result()
    start_comfyui()
`
	if v := findBlockingModelPullInBootstrap(badBlockingBootstrap); len(v) == 0 {
		t.Fatalf("Python bootstrap contract FAILED to catch model download blocking before start_comfyui()")
	}

	badColabExecModelPull := `package bad
func execRemoteModelDownloadBatch() {
	_, _ = instCli.Exec(ctx, sess, script, 3600, envMap, "[models]", nil)
}`
	if v, err := findColabExecInModelDownloads("bad6.go", badColabExecModelPull); err != nil || len(v) != 1 {
		t.Fatalf("AST scanner FAILED to catch colab .Exec() inside runtime model downloads: v=%v err=%v", v, err)
	}
}

// findHardCappedListRecentOutputs inspects Go AST and forbids passing a positive literal cap
// (such as 40) to ListRecentOutputs inside overview handlers, preventing silent gallery truncation.
func findHardCappedListRecentOutputs(filename string, src any) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}
	var violations []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) < 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "ListRecentOutputs" {
			return true
		}
		if lit, ok := call.Args[1].(*ast.BasicLit); ok && lit.Kind == token.INT && lit.Value != "0" {
			pos := fset.Position(call.Pos())
			violations = append(violations, fmt.Sprintf(
				"%s:%d: ListRecentOutputs uses hardcoded cap %s — MUST pass 0 so gallery never silently truncates user images",
				pos.Filename, pos.Line, lit.Value,
			))
		}
		return true
	})
	return violations, nil
}

// findBlockingModelPullInBootstrap statically inspects bootstrap_comfy.py and forbids
// downloading or awaiting direct_models before ComfyUI starts.
func findBlockingModelPullInBootstrap(pySrc string) []string {
	var violations []string
	if strings.Contains(pySrc, "pull_direct_models") {
		violations = append(violations, "bootstrap_comfy.py must NOT invoke pull_direct_models during boot — model downloads MUST run asynchronously AFTER ComfyUI is ready")
	}
	if strings.Contains(pySrc, "f_models.result()") {
		violations = append(violations, "bootstrap_comfy.py must NOT block boot on f_models.result() before start_comfyui()")
	}
	return violations
}

func TestStaticContract_BootstrapNeverBlocksComfyStartOnModelDownloads(t *testing.T) {
	root := repoRoot(t)
	bootPath := filepath.Join(root, "modules", "comfyui", "assets", "bootstrap_comfy.py")
	raw, err := os.ReadFile(bootPath)
	if err != nil {
		t.Fatalf("read bootstrap_comfy.py failed: %v", err)
	}
	if v := findBlockingModelPullInBootstrap(string(raw)); len(v) > 0 {
		t.Fatalf("STATIC BOOT-DECOUPLING VIOLATION(S):\n  - %s", strings.Join(v, "\n  - "))
	}
}

func TestStaticContract_OverviewNeverHardCapsOutputsToSmallLimit(t *testing.T) {
	root := repoRoot(t)
	pluginPath := filepath.Join(root, "plugins", "comfyui-colab", "plugin.go")
	v, err := findHardCappedListRecentOutputs(pluginPath, nil)
	if err != nil {
		t.Fatalf("parse plugin.go failed: %v", err)
	}
	if len(v) > 0 {
		t.Fatalf("STATIC GALLERY TRUNCATION VIOLATION(S):\n  - %s", strings.Join(v, "\n  - "))
	}
}

// findColabExecInModelDownloads inspects Go AST and forbids runtime model download logic
// from calling colab CLI .Exec() or .Upload(), preventing regression onto the flaky Jupyter
// kernel WebSocket channel (must use the persistent SSH-forwarded model agent instead).
func findColabExecInModelDownloads(filename string, src any) ([]string, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, filename, src, 0)
	if err != nil {
		return nil, err
	}
	var violations []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if sel.Sel.Name == "Exec" || sel.Sel.Name == "Upload" {
			pos := fset.Position(call.Pos())
			violations = append(violations, fmt.Sprintf(
				"%s:%d: model_downloads.go calls .%s(...) — runtime model downloads MUST use the SSH-tunneled model agent HTTP API instead of colab exec",
				pos.Filename, pos.Line, sel.Sel.Name,
			))
		}
		return true
	})
	return violations, nil
}

func TestStaticContract_RuntimeModelDownloadsUseSSHAgentNotColabExec(t *testing.T) {
	root := repoRoot(t)
	dlPath := filepath.Join(root, "plugins", "comfyui-colab", "model_downloads.go")
	v, err := findColabExecInModelDownloads(dlPath, nil)
	if err != nil {
		t.Fatalf("parse model_downloads.go failed: %v", err)
	}
	if len(v) > 0 {
		t.Fatalf("STATIC SSH-AGENT TRANSPORT VIOLATION(S):\n  - %s", strings.Join(v, "\n  - "))
	}

	agentPath := filepath.Join(root, "modules", "comfyui", "assets", "model_agent.py")
	agentRaw, err := os.ReadFile(agentPath)
	if err != nil {
		t.Fatalf("missing remote SSH model agent script %s: %v", agentPath, err)
	}
	agentSrc := string(agentRaw)
	for _, req := range []struct {
		needle string
		reason string
	}{
		{"127.0.0.1", "model_agent.py must bind strictly to loopback 127.0.0.1"},
		{"Authorization", "model_agent.py must enforce Bearer token authentication"},
		{"/health", "model_agent.py must expose /health endpoint"},
		{"/pull", "model_agent.py must expose /pull endpoint"},
		{"/status", "model_agent.py must expose /status endpoint"},
		{"/tmp/gateway_heartbeat", "model_agent.py must touch remote watchdog heartbeat during downloads"},
	} {
		if !strings.Contains(agentSrc, req.needle) {
			t.Errorf("model_agent.py contract missing %q (%s)", req.needle, req.reason)
		}
	}

	bootPath := filepath.Join(root, "modules", "comfyui", "assets", "bootstrap_comfy.py")
	bootRaw, err := os.ReadFile(bootPath)
	if err != nil {
		t.Fatalf("read bootstrap_comfy.py failed: %v", err)
	}
	if !strings.Contains(string(bootRaw), "start_model_agent") {
		t.Fatal("bootstrap_comfy.py must start remote model_agent daemon alongside watchdog and ComfyUI")
	}
}

func TestStaticContract_WatchdogNeverEnforcesDefaultHardMaxCutoff(t *testing.T) {
	root := repoRoot(t)

	wdPath := filepath.Join(root, "modules", "colab", "assets", "watchdog.py")
	wdRaw, err := os.ReadFile(wdPath)
	if err != nil {
		t.Fatalf("read watchdog.py failed: %v", err)
	}
	wdSrc := string(wdRaw)
	if strings.Contains(wdSrc, `cfg.get("hard_max_seconds", 10800)`) {
		t.Fatal("watchdog.py must NOT default hard_max_seconds to 10800 (3h cutoff kills active user sessions)")
	}
	if !strings.Contains(wdSrc, "hard_max > 0 and uptime >= hard_max") {
		t.Fatal("watchdog.py must guard hard_max with `hard_max > 0 and uptime >= hard_max` so 0 disables wall-clock cutoff")
	}
	if !strings.Contains(wdSrc, "/history?max_items=1") {
		t.Fatal("watchdog.py must inspect ComfyUI /history?max_items=1 so fast/preview generations between ticks count as active")
	}

	optPath := filepath.Join(root, "plugins", "comfyui-colab", "options.go")
	optRaw, err := os.ReadFile(optPath)
	if err != nil {
		t.Fatalf("read options.go failed: %v", err)
	}
	optSrc := string(optRaw)
	if strings.Contains(optSrc, "HardMaxSeconds:     10800") || strings.Contains(optSrc, "HardMaxSeconds: 10800") {
		t.Fatal("options.go must NOT hardcode a 3-hour default HardMaxSeconds cutoff; default MUST be 0 (unlimited while active)")
	}
}
