package main

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"
)

//go:embed workbench.html workbench.css workbench.js
var workbenchFiles embed.FS

type runState struct {
	Running  bool         `json:"running"`
	Selected []string     `json:"selected,omitempty"`
	Current  string       `json:"current,omitempty"`
	Results  []caseResult `json:"results,omitempty"`
	Report   *auditReport `json:"report,omitempty"`
	Error    string       `json:"error,omitempty"`
}

type workbench struct {
	ctx     context.Context
	runner  func(context.Context, []auditCase, func(string, []caseResult)) (auditReport, error)
	mu      sync.Mutex
	state   runState
	runDone chan struct{}
}

func serve(ctx context.Context, args []string, out io.Writer) (int, error) {
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	port := flags.Int("port", 5196, "local HTTP port")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, printLine(out, usage)
		}
		return 2, err
	}
	if flags.NArg() != 0 || *port < 0 || *port > 65535 {
		return 2, errors.New("serve accepts only -port (0 through 65535)")
	}
	listener, err := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(*port)))
	if err != nil {
		return 1, err
	}
	defer listener.Close()
	addr := listener.Addr().String()
	if err := printLine(out, "http://"+addr+"/"); err != nil {
		return 1, err
	}

	runCtx, cancel := context.WithCancel(ctx)
	w := &workbench{ctx: runCtx, runner: runAudit}
	defer func() {
		cancel()
		w.mu.Lock()
		done := w.runDone
		w.mu.Unlock()
		if done != nil {
			<-done
		}
	}()
	server := &http.Server{
		Handler: w.handler(addr), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second, IdleTimeout: 30 * time.Second,
	}
	serverDone := make(chan error, 1)
	go func() { serverDone <- server.Serve(listener) }()
	select {
	case err := <-serverDone:
		return 1, err
	case <-ctx.Done():
		shutdownCtx, stop := context.WithTimeout(context.Background(), 5*time.Second)
		defer stop()
		if err := server.Shutdown(shutdownCtx); err != nil {
			return 1, errors.Join(err, server.Close())
		}
		return 0, nil
	}
}

func (w *workbench) handler(addr string) http.Handler {
	mux := http.NewServeMux()
	for pattern, file := range map[string]string{
		"GET /{$}": "workbench.html", "GET /workbench.css": "workbench.css", "GET /workbench.js": "workbench.js",
	} {
		mux.HandleFunc(pattern, func(out http.ResponseWriter, request *http.Request) {
			http.ServeFileFS(out, request, workbenchFiles, file)
		})
	}
	mux.HandleFunc("GET /api/cases", func(out http.ResponseWriter, _ *http.Request) {
		writeJSON(out, http.StatusOK, catalog)
	})
	mux.HandleFunc("GET /api/state", func(out http.ResponseWriter, _ *http.Request) {
		w.mu.Lock()
		state := w.state
		w.mu.Unlock()
		writeJSON(out, http.StatusOK, state)
	})
	mux.HandleFunc("POST /api/run", func(out http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Origin") != "http://"+addr {
			http.Error(out, "请从本机工作台启动测试", http.StatusForbidden)
			return
		}
		w.start(out, request)
	})
	return http.HandlerFunc(func(out http.ResponseWriter, request *http.Request) {
		out.Header().Set("Cache-Control", "no-store")
		out.Header().Set("X-Content-Type-Options", "nosniff")
		out.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		if request.Host != addr {
			http.Error(out, "请使用启动时显示的本机地址", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(out, request)
	})
}

func (w *workbench) start(out http.ResponseWriter, request *http.Request) {
	if mediaType, _, _ := mime.ParseMediaType(request.Header.Get("Content-Type")); mediaType != "application/json" {
		http.Error(out, "需要 JSON 请求", http.StatusUnsupportedMediaType)
		return
	}
	var selection struct {
		Only *string `json:"only"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(out, request.Body, 1024))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&selection); err != nil || selection.Only == nil {
		http.Error(out, "请提供用例编号或分组", http.StatusBadRequest)
		return
	}
	if err := decoder.Decode(new(json.RawMessage)); !errors.Is(err, io.EOF) {
		http.Error(out, "请求只接受一个 JSON 对象", http.StatusBadRequest)
		return
	}
	cases, err := selectCases(*selection.Only)
	if err != nil {
		http.Error(out, err.Error(), http.StatusBadRequest)
		return
	}
	selected := make([]string, 0, len(cases))
	for _, c := range cases {
		selected = append(selected, c.ID)
	}

	w.mu.Lock()
	if w.ctx.Err() != nil || w.state.Running {
		w.mu.Unlock()
		http.Error(out, "当前无法启动新测试，请等待正在运行的测试完成", http.StatusConflict)
		return
	}
	state := runState{Running: true, Selected: selected}
	w.state = state
	w.runDone = make(chan struct{})
	w.mu.Unlock()
	go w.run(cases)
	writeJSON(out, http.StatusAccepted, state)
}

func (w *workbench) run(cases []auditCase) {
	report, err := w.runner(w.ctx, cases, func(current string, results []caseResult) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.state.Current = current
		w.state.Results = slices.Clone(results)
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	w.state.Running = false
	w.state.Current = ""
	w.state.Results = nil
	if report.Version != 0 {
		w.state.Report = &report
	}
	if err != nil {
		w.state.Error = fmt.Sprint(err)
	}
	close(w.runDone)
}

func writeJSON(out http.ResponseWriter, status int, value any) {
	out.Header().Set("Content-Type", "application/json; charset=utf-8")
	out.WriteHeader(status)
	_ = json.NewEncoder(out).Encode(value)
}
