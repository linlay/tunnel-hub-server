package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWorkbenchRunsSelectionAndPublishesProgress(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w := &workbench{ctx: ctx, runner: func(ctx context.Context, cases []auditCase, progress func(string, []caseResult)) (auditReport, error) {
		firstResult := caseResult{auditCase: cases[0], Status: "passed"}
		progress(cases[1].ID, []caseResult{firstResult})
		close(started)
		select {
		case <-release:
		case <-ctx.Done():
		}
		return auditReport{Version: reportVersion, Results: []caseResult{firstResult, {auditCase: cases[1], Status: "skipped"}}}, nil
	}}
	handler := w.handler("127.0.0.1:5196")
	request := func(method, path, origin, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:5196"+path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Origin", origin)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, r)
		return response
	}
	const origin = "http://127.0.0.1:5196"
	if response := request(http.MethodGet, "/", "", ""); response.Code != 200 || !strings.Contains(response.Body.String(), "运行全部") {
		t.Fatalf("workbench page: %d %s", response.Code, response.Body.String())
	}
	if response := request(http.MethodPost, "/api/run", "https://other.example.test", `{"only":"webapp"}`); response.Code != 403 {
		t.Fatalf("cross-origin start returned %d", response.Code)
	}
	if response := request(http.MethodPost, "/api/run", origin, `{"only":"nonexistent"}`); response.Code != 400 {
		t.Fatalf("invalid selection returned %d", response.Code)
	}
	if response := request(http.MethodPost, "/api/run", origin, `{"only":"webapp"}`); response.Code != 202 {
		t.Fatalf("start returned %d: %s", response.Code, response.Body.String())
	}
	<-started
	state := func() runState {
		response := request(http.MethodGet, "/api/state", "", "")
		var snapshot runState
		if err := json.Unmarshal(response.Body.Bytes(), &snapshot); err != nil || response.Code != 200 {
			t.Fatalf("state: %d %s (%v)", response.Code, response.Body.String(), err)
		}
		return snapshot
	}
	if snapshot := state(); !snapshot.Running || snapshot.Current != "W02" || len(snapshot.Results) != 1 || snapshot.Results[0].ID != "W01" {
		t.Fatalf("unexpected progress: %+v", snapshot)
	}
	if response := request(http.MethodPost, "/api/run", origin, `{"only":"T01"}`); response.Code != 409 {
		t.Fatalf("concurrent start returned %d", response.Code)
	}
	close(release)
	<-w.runDone
	if snapshot := state(); snapshot.Running || snapshot.Report == nil || len(snapshot.Report.Results) != 2 || snapshot.Report.Results[1].Status != "skipped" {
		t.Fatalf("unexpected final state: %+v", snapshot)
	}
}
