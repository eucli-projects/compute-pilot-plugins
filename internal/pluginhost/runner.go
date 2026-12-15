package pluginhost

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"compute-pilot-plugins/internal/plugin"
	"compute-pilot-plugins/internal/protocol"
)

type Factory func(id string, options map[string]any) (plugin.ScenarioPlugin, error)

type eventFrame struct {
	Event   string `json:"event"`
	Line    string `json:"line,omitempty"`
	Payload any    `json:"payload,omitempty"`
}

type emitterHub struct {
	mu   sync.Mutex
	subs map[chan eventFrame]struct{}
}

func newEmitterHub() *emitterHub {
	return &emitterHub{subs: make(map[chan eventFrame]struct{})}
}

func (h *emitterHub) publish(ev eventFrame) {
	h.mu.Lock()
	for ch := range h.subs {
		select {
		case ch <- ev:
		default:
		}
	}
	h.mu.Unlock()
}

func (h *emitterHub) subscribe() (chan eventFrame, func()) {
	ch := make(chan eventFrame, 64)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch, func() {
		h.mu.Lock()
		delete(h.subs, ch)
		h.mu.Unlock()
	}
}

func (h *emitterHub) NotifyInstancesChanged() {
	h.publish(eventFrame{Event: "instances.updated"})
}

func (h *emitterHub) EmitEvent(event string, payload any) {
	h.publish(eventFrame{Event: event, Payload: payload})
}

func (h *emitterHub) EmitLog(_ string, line string) {
	h.publish(eventFrame{Event: "plugin.log", Line: line})
}

// Run executes a standalone out-of-process scenario plugin binary compatible with compute-pilotd protocol v1.
func Run(defaultID string, factory Factory) {
	var (
		showVersion  = flag.Bool("version", false, "Print plugin id and version and exit")
		showManifest = flag.Bool("manifest", false, "Print plugin manifest JSON and exit")
		serve        = flag.Bool("serve", false, "Run loopback HTTP plugin server")
		listenAddr   = flag.String("listen", "127.0.0.1:0", "Loopback address to bind in --serve mode")
	)
	flag.Parse()

	if *showVersion || *showManifest || !*serve {
		probe, err := factory(defaultID, map[string]any{})
		if err != nil {
			log.Fatalf("[pluginhost] construct %s failed: %v", defaultID, err)
		}
		m := probe.Manifest()
		if *showManifest {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(m)
			return
		}
		ver := strings.TrimSpace(m.Version)
		if ver == "" {
			ver = protocol.ServerVersion
		}
		fmt.Printf("%s %s\n", defaultID, ver)
		return
	}

	pluginID := strings.TrimSpace(os.Getenv("CP_PLUGIN_ID"))
	if pluginID == "" {
		pluginID = defaultID
	}
	token := strings.TrimSpace(os.Getenv("CP_PLUGIN_TOKEN"))
	dataDir := strings.TrimSpace(os.Getenv("CP_PLUGIN_DATA_DIR"))
	globalDir := strings.TrimSpace(os.Getenv("CP_GLOBAL_DATA_DIR"))
	outDir := strings.TrimSpace(os.Getenv("CP_OUTPUT_DIR"))
	wfDir := strings.TrimSpace(os.Getenv("CP_WORKFLOWS_DIR"))

	if dataDir == "" {
		tmp, _ := os.MkdirTemp("", "cp-plugin-"+pluginID+"-*")
		dataDir = tmp
	}
	if globalDir == "" {
		globalDir = filepath.Dir(dataDir)
	}
	if outDir == "" {
		outDir = filepath.Join(globalDir, "outputs")
	}

	opts := map[string]any{}
	if rawOpts := strings.TrimSpace(os.Getenv("CP_PLUGIN_OPTIONS_JSON")); rawOpts != "" {
		if err := json.Unmarshal([]byte(rawOpts), &opts); err != nil {
			log.Fatalf("[pluginhost] invalid CP_PLUGIN_OPTIONS_JSON: %v", err)
		}
	}

	p, err := factory(pluginID, opts)
	if err != nil {
		log.Fatalf("[pluginhost] factory %s failed: %v", pluginID, err)
	}

	hub := newEmitterHub()
	ctx, stopSig := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSig()

	hctx := plugin.HostContext{
		PluginID:      pluginID,
		DataDir:       dataDir,
		GlobalDataDir: globalDir,
		OutputDir:     outDir,
		WorkflowsDir:  wfDir,
		Events:        hub,
		AllocatePort:  allocateLoopbackPort,
	}
	if err := p.Init(ctx, hctx); err != nil {
		log.Fatalf("[pluginhost] init %s failed: %v", pluginID, err)
	}

	srvCtx, cancelSrv := context.WithCancel(ctx)
	defer cancelSrv()

	// Parent-death guard: if the host process crashes or is force-killed, stdin closes (EOF) -> exit cleanly with zero orphans.
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		cancelSrv()
	}()

	handler := NewHTTPHandler(p, hub, token, cancelSrv)
	ln, err := net.Listen("tcp", *listenAddr)
	if err != nil {
		_ = p.Shutdown(context.Background())
		log.Fatalf("[pluginhost] listen %s failed: %v", *listenAddr, err)
	}

	httpSrv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-srvCtx.Done()
		sCtx, sCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer sCancel()
		_ = p.Shutdown(sCtx)
		_ = httpSrv.Shutdown(sCtx)
	}()

	_, hasUI := p.(plugin.UIProvider)
	handshake, _ := json.Marshal(map[string]any{
		"ready":            true,
		"protocol_version": 1,
		"http_url":         "http://" + ln.Addr().String(),
		"has_ui":           hasUI,
		"manifest":         p.Manifest(),
	})
	fmt.Println(string(handshake))

	if err := httpSrv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Fatalf("[pluginhost] serve error: %v", err)
	}
}

// NewHTTPHandler exposes the v1 loopback HTTP+JSON+NDJSON protocol for any ScenarioPlugin.
func NewHTTPHandler(p plugin.ScenarioPlugin, hub *emitterHub, token string, onShutdown func()) http.Handler {
	mux := http.NewServeMux()
	withAuth := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if token != "" {
				got := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
				if subtle.ConstantTimeCompare([]byte(got), []byte(token)) != 1 {
					writeJSON(w, http.StatusUnauthorized, map[string]string{"message": "unauthorized"})
					return
				}
			}
			next(w, r)
		}
	}

	// Detach plugin lifecycle endpoints (start/stop/invoke) from transient HTTP client disconnects;
	// cancel only when the plugin process itself shuts down.
	opCtx, cancelOps := context.WithCancel(context.Background())

	mux.HandleFunc("/_plugin/instances", withAuth(func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, p.Instances())
	}))

	mux.HandleFunc("/_plugin/start", withAuth(func(w http.ResponseWriter, r *http.Request) {
		var req protocol.StartRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		sum, err := p.Start(opCtx, req)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, sum)
	}))

	mux.HandleFunc("/_plugin/stop", withAuth(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			InstanceID string `json:"instance_id"`
			Reason     string `json:"reason"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if err := p.Stop(opCtx, body.InstanceID, body.Reason); err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	}))

	mux.HandleFunc("/_plugin/invoke/", withAuth(func(w http.ResponseWriter, r *http.Request) {
		action := strings.TrimSpace(strings.TrimPrefix(r.URL.Path, "/_plugin/invoke/"))
		var req protocol.ActionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		resp, err := p.Invoke(opCtx, action, req)
		if err != nil {
			writeJSON(w, http.StatusBadGateway, map[string]string{"message": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}))

	mux.HandleFunc("/_plugin/shutdown", withAuth(func(w http.ResponseWriter, r *http.Request) {
		cancelOps()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		if onShutdown != nil {
			time.AfterFunc(50*time.Millisecond, onShutdown)
		}
	}))

	mux.HandleFunc("/_plugin/events", withAuth(newEventsHandler(hub)))

	mux.HandleFunc("/_plugin/api/", withAuth(func(w http.ResponseWriter, r *http.Request) {
		hp, ok := p.(plugin.HTTPRouteProvider)
		if !ok || hp.HTTPHandler() == nil {
			writeJSON(w, http.StatusNotFound, map[string]string{"message": "no plugin HTTP handler"})
			return
		}
		r2 := r.Clone(r.Context())
		r2.URL.Path = "/" + strings.TrimPrefix(r.URL.Path, "/_plugin/api/")
		hp.HTTPHandler().ServeHTTP(w, r2)
	}))

	mux.HandleFunc("/_plugin/ui/", withAuth(newUIHandler(p)))

	return mux
}

func newEventsHandler(hub *emitterHub) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"message": "streaming unsupported"})
			return
		}
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		flusher.Flush()

		ch, unsub := hub.subscribe()
		defer unsub()
		for {
			select {
			case <-r.Context().Done():
				return
			case ev := <-ch:
				raw, err := json.Marshal(ev)
				if err != nil {
					continue
				}
				_, _ = w.Write(append(raw, '\n'))
				flusher.Flush()
			}
		}
	}
}

func newUIHandler(p plugin.ScenarioPlugin) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		up, ok := p.(plugin.UIProvider)
		if !ok {
			http.NotFound(w, r)
			return
		}
		uiFS, entry := up.UIAssets()
		if uiFS == nil {
			http.NotFound(w, r)
			return
		}
		rel := strings.TrimPrefix(path.Clean("/"+strings.TrimPrefix(r.URL.Path, "/_plugin/ui/")), "/")
		if rel == "" || rel == "." {
			rel = entry
			if rel == "" {
				rel = "index.html"
			}
		}
		if strings.Contains(rel, "..") {
			http.Error(w, "invalid path", http.StatusBadRequest)
			return
		}
		data, err := fs.ReadFile(uiFS, rel)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		setUIAssetContentType(w, rel)
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(data)
	}
}

func setUIAssetContentType(w http.ResponseWriter, rel string) {
	switch strings.ToLower(filepath.Ext(rel)) {
	case ".html":
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
	case ".js", ".mjs":
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	case ".css":
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case ".svg":
		w.Header().Set("Content-Type", "image/svg+xml")
	case ".json":
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
	}
}

func allocateLoopbackPort(preferred int) (int, error) {
	if preferred <= 0 {
		preferred = 18188
	}
	for port := preferred; port < preferred+200; port++ {
		ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
		if err == nil {
			_ = ln.Close()
			return port, nil
		}
	}
	return 0, fmt.Errorf("no free loopback port starting from %d", preferred)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
