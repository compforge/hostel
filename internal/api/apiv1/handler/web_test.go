// Copyright 2026 Li Qiankun
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package handler

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	apiview "github.com/qiankunli/hostel/internal/api/apiv1/view"
	"github.com/qiankunli/hostel/internal/bed/executor"
	"github.com/qiankunli/hostel/internal/bed/filesystem/isolation"
	bed "github.com/qiankunli/hostel/internal/bed/manager"
	hostfacts "github.com/qiankunli/hostel/internal/host/facts"
	"github.com/qiankunli/hostel/protocol"
)

func newTestServer(t *testing.T) *testServer {
	t.Helper()
	root := t.TempDir()
	mgr, err := bed.NewManager(hostfacts.Collect(), root, "/bin/bash", isolation.New(hostfacts.Collect(), "shared", root), nil, 0, nil)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if err := mgr.Close(ctx); err != nil {
			t.Errorf("close manager: %v", err)
		}
	})
	return NewServer(mgr)
}

func newTestServerWithBed(t *testing.T) *testServer {
	t.Helper()
	s := newTestServer(t)
	if _, err := declareTestBed(s.mgr, t.Context(), "test-bed"); err != nil {
		t.Fatal(err)
	}
	return s
}

func do(t *testing.T, s *testServer, method, path string, body io.Reader, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(method, path, body)
	// Select the explicitly declared fixture Bed; query/header overrides still win.
	if req.URL.Query().Get("bed") == "" {
		req.Header.Set(BedHeader, "test-bed")
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, req)
	return rec
}

func createBedAndWait(t *testing.T, s *testServer, id string) *httptest.ResponseRecorder {
	t.Helper()
	rec := do(t, s, http.MethodPost, "/v1/beds", strings.NewReader(`{"id":"`+id+`","pillows":[{"name":"main","mounts":[{"volume":"workspace","path":"/workspace"}]}]}`), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusAccepted && rec.Code != http.StatusOK {
		t.Fatalf("create bed %s = %d %s", id, rec.Code, rec.Body.String())
	}
	return waitBedReady(t, s, id)
}

func waitBedReady(t *testing.T, s *testServer, id string) *httptest.ResponseRecorder {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for {
		rec := do(t, s, http.MethodGet, "/v1/beds/"+id, nil, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("get bed %s = %d %s", id, rec.Code, rec.Body.String())
		}
		var view protocol.BedDetail
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
			t.Fatalf("decode bed %s: %v", id, err)
		}
		if view.Status.Lifecycle.Readiness.Ready {
			return rec
		}
		if time.Now().After(deadline) {
			t.Fatalf("bed %s did not become ready: %s", id, rec.Body.String())
		}
		time.Sleep(time.Millisecond)
	}
}

func TestPingAndHealthz(t *testing.T) {
	s := newTestServer(t)
	if rec := do(t, s, "GET", "/ping", nil, nil); rec.Code != 200 || rec.Body.String() != "pong" {
		t.Fatalf("/ping = %d %q", rec.Code, rec.Body.String())
	}
	rec := do(t, s, "GET", "/healthz", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("/healthz = %d", rec.Code)
	}
	var h map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &h)
	iso, _ := h["isolation"].(map[string]any)
	bedUser, _ := h["bed_user"].(map[string]any)
	accounting, _ := h["resource_accounting"].(map[string]any)
	if h["ok"] != true || iso == nil || len(iso) != 1 || iso["effective"] != "dorm" || h["isolator"] != "direct" {
		t.Fatalf("/healthz body = %v", h)
	}
	if accounting == nil || accounting["backend"] != "noop" || accounting["available"] != false {
		t.Fatalf("/healthz resource_accounting = %v", accounting)
	}
	if bedUser == nil || bedUser["strategy"] != "fixed" {
		t.Fatalf("/healthz bed_user = %v", bedUser)
	}
	if h["occupied_beds"] != float64(0) || h["resident_beds"] != float64(0) {
		t.Fatalf("/healthz bed counts = occupied:%v resident:%v, want 0/0 for an empty instance", h["occupied_beds"], h["resident_beds"])
	}
	if h["bed_pressure_threshold_percent"] != float64(80) {
		t.Fatalf("/healthz bed pressure threshold = %v, want 80", h["bed_pressure_threshold_percent"])
	}
	if h["executor_backend"] != "local" || h["spawner"] != nil {
		t.Fatalf("/healthz executor fields = %v", h)
	}
}

func TestStatus(t *testing.T) {
	s := newTestServerWithBed(t)
	rec := do(t, s, http.MethodGet, "/v1/status", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("/v1/status = %d %s", rec.Code, rec.Body.String())
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode diagnostics: %v", err)
	}
	if body["schema_version"] != float64(15) {
		t.Fatalf("diagnostics schema_version = %v", body["schema_version"])
	}
	if _, exists := body["beds"]; exists {
		t.Fatal("/v1/status must not include the Bed inventory")
	}
	if _, ok := body["components"]; ok {
		t.Fatal("unexpected legacy components field")
	}
	room, ok := body["isolation"].(map[string]any)
	if !ok || len(room) != 1 || room["effective"] == "" {
		t.Fatalf("isolation must report only attained room: %v", room)
	}
	subsystems, _ := body["subsystems"].(map[string]any)
	networkFacts, _ := subsystems["network"].(map[string]any)
	mtu, _ := networkFacts["mtu"].(map[string]any)
	if mtu["source"] != "detected" && mtu["source"] != "fallback" {
		t.Fatalf("network startup MTU is missing: %v", mtu)
	}
	if value, ok := mtu["value"].(float64); !ok || value <= 0 {
		t.Fatalf("network startup MTU has no value: %v", mtu)
	}
	isolationFacts, _ := subsystems["filesystem"].(map[string]any)
	if view, ok := isolationFacts["process_view"].(map[string]any); !ok || view["mode"] == "" {
		t.Fatalf("filesystem process_view = %v", isolationFacts)
	}
	host, _ := body["host"].(map[string]any)
	system, _ := host["fact"].(map[string]any)
	hostStatus, _ := host["status"].(map[string]any)
	if _, ok := hostStatus["ports"].([]any); !ok {
		t.Fatalf("host.status.ports must be an array: %v", hostStatus)
	}
	if _, exists := body["ports"]; exists {
		t.Fatal("ports duplicated at top level")
	}
	if len(host) != 2 {
		t.Fatalf("host must contain only fact and status: %v", host)
	}
	if _, exists := isolationFacts["system"]; exists {
		t.Fatal("host facts duplicated under filesystem subsystem")
	}
	runtimeFacts, _ := system["runtime"].(map[string]any)
	process, _ := system["process"].(map[string]any)
	securityModules, _ := system["security_modules"].(map[string]any)
	namespaceLimits, _ := system["namespace_limits"].(map[string]any)
	kernelFeatures, _ := system["kernel_features"].(map[string]any)
	ptraceFacts, _ := system["ptrace"].(map[string]any)
	probes, _ := isolationFacts["probes"].(map[string]any)
	privilegeFacts, _ := subsystems["privilege"].(map[string]any)
	environmentFacts, _ := body["environment"].(map[string]any)
	bedUser, _ := privilegeFacts["bed_user"].(map[string]any)
	if runtimeFacts["os"] == "" || runtimeFacts["arch"] == "" || process == nil ||
		securityModules == nil || namespaceLimits == nil || kernelFeatures == nil || ptraceFacts == nil {
		t.Fatalf("diagnostics system facts = %v", system)
	}
	if probes["bwrap"] == nil || probes["landlock"] == nil || probes["pathshim"] == nil ||
		probes["proot"] == nil || probes["ptrace"] == nil || probes["uid"] == nil {
		t.Fatalf("diagnostics probes = %v", probes)
	}
	usernsClone, _ := namespaceLimits["unprivileged_userns_clone"].(map[string]any)
	if _, hasValue := usernsClone["value"]; !hasValue || usernsClone["read_error"] == nil {
		t.Fatalf("diagnostics userns knob must preserve value and read_error: %v", usernsClone)
	}
	yamaScope, _ := ptraceFacts["yama_scope"].(map[string]any)
	if _, hasValue := yamaScope["value"]; !hasValue || yamaScope["read_error"] == nil {
		t.Fatalf("diagnostics ptrace scope must preserve value and read_error: %v", yamaScope)
	}
	bwrapProbe, _ := probes["bwrap"].(map[string]any)
	if _, exists := bwrapProbe["attempted"]; !exists {
		t.Fatalf("diagnostics bwrap probe missing attempted: %v", bwrapProbe)
	}
	if _, exists := bwrapProbe["exit_code"]; !exists {
		t.Fatalf("diagnostics bwrap probe missing exit_code: %v", bwrapProbe)
	}
	ptraceProbe, _ := probes["ptrace"].(map[string]any)
	if _, exists := ptraceProbe["attempted"]; !exists {
		t.Fatalf("diagnostics ptrace probe missing attempted: %v", ptraceProbe)
	}
	if _, exists := ptraceProbe["error"]; !exists {
		t.Fatalf("diagnostics ptrace probe missing error: %v", ptraceProbe)
	}
	for _, name := range []string{"pathshim", "proot"} {
		helperProbe, _ := probes[name].(map[string]any)
		if helperProbe["configured_path"] != name {
			t.Fatalf("diagnostics %s configured path = %v", name, helperProbe)
		}
		for _, field := range []string{"resolved_path", "exists", "executable", "attempted", "exit_code", "error"} {
			if _, exists := helperProbe[field]; !exists {
				t.Fatalf("diagnostics %s probe missing %s: %v", name, field, helperProbe)
			}
		}
	}
	if isolationFacts["requested"] != "shared" || isolationFacts["effective"] != "shared" ||
		isolationFacts["mechanism"] != "direct" {
		t.Fatalf("diagnostics isolation = %v", isolationFacts)
	}
	if bedUser == nil || bedUser["strategy"] != "fixed" {
		t.Fatalf("diagnostics bed_user = %v", bedUser)
	}
	if privilegeFacts["helper"] == nil || privilegeFacts["requirements"] == nil {
		t.Fatalf("diagnostics privilege = %v", privilegeFacts)
	}
	if _, exists := privilegeFacts["ready"]; exists || privilegeFacts["preconditions_satisfied"] == nil {
		t.Fatalf("diagnostics privilege preconditions = %v", privilegeFacts)
	}
	if environmentFacts["probe_status"] != bed.EnvironmentProbeNotRun {
		t.Fatalf("diagnostics environment = %v", environmentFacts)
	}
	for _, field := range []string{"network", "executor", "store", "resource"} {
		if subsystems[field] == nil {
			t.Fatalf("diagnostics missing subsystem %q: %v", field, body)
		}
	}
	storeFacts, _ := subsystems["store"].(map[string]any)
	resourceFacts, _ := subsystems["resource"].(map[string]any)
	accounting, _ := resourceFacts["accounting"].(map[string]any)
	if storeFacts["backend"] != "none" || storeFacts["default_sync"] != "noop" || accounting["backend"] != "noop" {
		t.Fatalf("diagnostics subsystem reports: store=%v resource=%v", storeFacts, resourceFacts)
	}
	if storeFacts["transfers_configured"] != false || storeFacts["transfers_available"] != nil {
		t.Fatalf("diagnostics store configuration = %v", storeFacts)
	}
	for _, field := range []string{"ok", "status", "issues", "remediation", "recommendations"} {
		if _, exists := body[field]; exists {
			t.Fatalf("diagnostics must not infer %q: %v", field, body)
		}
	}
}

func TestUploadInfoDownloadRoundTrip(t *testing.T) {
	s := newTestServerWithBed(t)

	// multipart upload with a metadata JSON part carrying the path.
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("metadata", `{"path":"/workspace/hi.txt"}`)
	fw, _ := mw.CreateFormFile("file", "hi.txt")
	_, _ = fw.Write([]byte("hello hostel"))
	_ = mw.Close()

	rec := do(t, s, "POST", "/files/upload", &buf, map[string]string{"Content-Type": mw.FormDataContentType()})
	if rec.Code != 200 {
		t.Fatalf("upload = %d %s", rec.Code, rec.Body.String())
	}

	// info returns a map keyed by the requested path.
	rec = do(t, s, "GET", "/files/info?path=/workspace/hi.txt", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("info = %d %s", rec.Code, rec.Body.String())
	}
	var info map[string]map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &info)
	if info["/workspace/hi.txt"]["type"] != "file" {
		t.Fatalf("info body = %v", info)
	}

	// download returns the bytes, with an explicit Content-Length so relays
	// (e.g. to S3 presigned PUT) never see a chunked body of unknown size.
	rec = do(t, s, "GET", "/files/download?path=/workspace/hi.txt", nil, nil)
	if rec.Code != 200 || rec.Body.String() != "hello hostel" {
		t.Fatalf("download = %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Length"); got != strconv.Itoa(len("hello hostel")) {
		t.Fatalf("download Content-Length = %q", got)
	}
}

func TestDormFileAPIsReadCommandAbsolutePathWhenEnabled(t *testing.T) {
	base := newTestServerWithBed(t)
	s := NewServer(base.mgr, WithDormReadFallbackRoot("/"))
	rawDir := t.TempDir()
	rawPath := filepath.Join(rawDir, "artifact.txt")
	body, err := json.Marshal(RunCommandRequest{
		Command: "printf 'carrier-first\\nsecond\\n' > " + strconv.Quote(rawPath),
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := do(t, s, http.MethodPost, "/command", bytes.NewReader(body), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("command absolute write = %d %s", rec.Code, rec.Body.String())
	}

	queryPath := url.QueryEscape(filepath.ToSlash(rawPath))
	rec = do(t, s, http.MethodGet, "/files/info?path="+queryPath, nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"path":"`+filepath.ToSlash(rawPath)+`"`) {
		t.Fatalf("fallback info = %d %s", rec.Code, rec.Body.String())
	}
	rec = do(t, s, http.MethodGet, "/files/download?path="+queryPath+"&offset=1&limit=1", nil, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "second\n" {
		t.Fatalf("fallback download = %d %q", rec.Code, rec.Body.String())
	}
	rec = do(t, s, http.MethodGet, "/directories/list?path="+url.QueryEscape(filepath.ToSlash(rawDir)), nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), filepath.ToSlash(rawPath)) {
		t.Fatalf("fallback list = %d %s", rec.Code, rec.Body.String())
	}
	rec = do(t, s, http.MethodGet, "/files/search?path="+url.QueryEscape(filepath.ToSlash(rawDir))+"&pattern=artifact.txt", nil, nil)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), filepath.ToSlash(rawPath)) {
		t.Fatalf("fallback search = %d %s", rec.Code, rec.Body.String())
	}

	b, ok := s.mgr.Get("test-bed")
	if !ok {
		t.Fatal("fixture Bed not found after command")
	}
	if err := b.BedFS().Write(filepath.ToSlash(rawPath), []byte("bed-local"), 0); err != nil {
		t.Fatal(err)
	}
	rec = do(t, s, http.MethodGet, "/files/download?path="+queryPath, nil, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "bed-local" {
		t.Fatalf("bed-local path must win = %d %q", rec.Code, rec.Body.String())
	}
	rec = do(t, s, http.MethodDelete, "/files?path="+queryPath, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete bed-local path = %d %s", rec.Code, rec.Body.String())
	}
	if raw, err := os.ReadFile(rawPath); err != nil || string(raw) != "carrier-first\nsecond\n" {
		t.Fatalf("mutation touched fallback path: content=%q err=%v", raw, err)
	}
}

func TestDormFileAPIsDoNotReadProcessRootByDefault(t *testing.T) {
	s := newTestServerWithBed(t)
	rawPath := filepath.Join(t.TempDir(), "carrier-only.txt")
	if err := os.WriteFile(rawPath, []byte("carrier"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := do(t, s, http.MethodGet, "/files/download?path="+url.QueryEscape(filepath.ToSlash(rawPath)), nil, nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("disabled fallback download = %d %s, want 404", rec.Code, rec.Body.String())
	}
}

func TestAbsolutePathAndCommandCwdShareBedHome(t *testing.T) {
	s := newTestServerWithBed(t)
	const clientPath = "/tmp/workspace/job/input.txt"

	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("metadata", `{"path":"`+clientPath+`"}`)
	fw, _ := mw.CreateFormFile("file", "input.txt")
	_, _ = fw.Write([]byte("bed-local"))
	_ = mw.Close()

	rec := do(t, s, "POST", "/files/upload", &buf, map[string]string{"Content-Type": mw.FormDataContentType()})
	if rec.Code != http.StatusOK {
		t.Fatalf("upload absolute path = %d %s", rec.Code, rec.Body.String())
	}

	// Echo symmetry ("own pod" contract): info reports the path exactly as sent,
	// not rewritten to a /workspace canonical form.
	rec = do(t, s, "GET", "/files/info?path="+clientPath, nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("info absolute path = %d %s", rec.Code, rec.Body.String())
	}
	var info map[string]map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &info)
	if info[clientPath]["path"] != clientPath {
		t.Fatalf("echo asymmetry: sent %q, reported %v", clientPath, info[clientPath]["path"])
	}

	rec = do(t, s, "POST", "/command",
		strings.NewReader(`{"command":"cat input.txt","cwd":"/tmp/workspace/job"}`),
		map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("command absolute cwd = %d %s", rec.Code, rec.Body.String())
	}
	var output string
	for _, ev := range parseSSE(t, rec.Body.String()) {
		if ev.Type == apiview.EventStdout {
			output += ev.Text
		}
	}
	if !strings.Contains(output, "bed-local") {
		t.Fatalf("command cwd and file API resolved different locations: %q", output)
	}
}

func TestCommandCwdCanBeBedRoot(t *testing.T) {
	s := newTestServerWithBed(t)
	rec := do(t, s, http.MethodPost, "/command",
		strings.NewReader(`{"command":"printf bed-root > marker.txt","cwd":"/"}`),
		map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("command cwd=/ = %d %s", rec.Code, rec.Body.String())
	}
	events := parseSSE(t, rec.Body.String())
	if len(events) == 0 || events[len(events)-1].Result == nil ||
		events[len(events)-1].Result.Process.ExitCode == nil ||
		*events[len(events)-1].Result.Process.ExitCode != 0 {
		t.Fatalf("command cwd=/ events = %+v", events)
	}

	rec = do(t, s, http.MethodGet, "/files/download?path=/marker.txt", nil, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "bed-root" {
		t.Fatalf("bed root file = %d %q", rec.Code, rec.Body.String())
	}
}

func TestCommandCwdPreservesHeredocTerminatorAtEOF(t *testing.T) {
	s := newTestServerWithBed(t)
	body, err := json.Marshal(RunCommandRequest{
		Command: "cat <<'PY'\nheredoc-ok\nPY",
		Cwd:     "/workspace",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := do(t, s, http.MethodPost, "/command", bytes.NewReader(body),
		map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("command heredoc = %d %s", rec.Code, rec.Body.String())
	}

	var stdout, stderr string
	var exitCode *int
	for _, event := range parseSSE(t, rec.Body.String()) {
		switch event.Type {
		case apiview.EventStdout:
			stdout += event.Text
		case apiview.EventStderr:
			stderr += event.Text
		case apiview.EventExecutionEnd:
			if event.Result != nil {
				exitCode = event.Result.Process.ExitCode
			}
		}
	}
	if stdout != "heredoc-ok\n" || stderr != "" || exitCode == nil || *exitCode != 0 {
		t.Fatalf("command heredoc stdout=%q stderr=%q exit_code=%v", stdout, stderr, exitCode)
	}
}

// parseSSE extracts the JSON event frames from an SSE body.
func parseSSE(t *testing.T, body string) []apiview.StreamEvent {
	t.Helper()
	var evs []apiview.StreamEvent
	for _, frame := range strings.Split(body, "\n\n") {
		frame = strings.TrimSpace(frame)
		if frame == "" {
			continue
		}
		var ev apiview.StreamEvent
		if err := json.Unmarshal([]byte(frame), &ev); err != nil {
			t.Fatalf("bad SSE frame %q: %v", frame, err)
		}
		evs = append(evs, ev)
	}
	return evs
}

func TestCommandForegroundSSE(t *testing.T) {
	s := newTestServerWithBed(t)
	rec := do(t, s, "POST", "/command", strings.NewReader(`{"command":"echo hostel-ok"}`),
		map[string]string{"Content-Type": "application/json"})
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type = %q", ct)
	}
	evs := parseSSE(t, rec.Body.String())
	var sawStarted, sawPing, sawStdout, sawFinished bool
	for _, ev := range evs {
		if ev.Type == apiview.EventExecutionStart && ev.ExecutionID != "" {
			sawStarted = true
		}
		if ev.Type == apiview.EventPing && ev.Text == "pong" {
			sawPing = true
		}
		if ev.Type == apiview.EventStdout && strings.Contains(ev.Text, "hostel-ok") {
			sawStdout = true
		}
		if ev.Type == apiview.EventExecutionEnd {
			sawFinished = true
			if ev.Result == nil || ev.Result.Process.ExitCode == nil || *ev.Result.Process.ExitCode != 0 {
				t.Fatalf("finished result = %+v", ev.Result)
			}
		}
	}
	if !sawStarted || !sawPing || !sawStdout || !sawFinished {
		t.Fatalf("SSE missing events: started=%v ping=%v stdout=%v finished=%v (%+v)", sawStarted, sawPing, sawStdout, sawFinished, evs)
	}
}

func TestCommandSilentExecStartsStreamBeforeCompletion(t *testing.T) {
	s := newTestServerWithBed(t)
	ts := httptest.NewServer(s)
	defer ts.Close()

	client := ts.Client()
	client.Timeout = time.Second
	resp, err := client.Post(ts.URL+"/command?bed=test-bed", "application/json", strings.NewReader(`{"command":"sleep 2"}`))
	if err != nil {
		t.Fatalf("wait for command stream headers: %v", err)
	}
	defer resp.Body.Close()

	frame, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil {
		t.Fatalf("read first command event: %v", err)
	}
	var ev apiview.StreamEvent
	if err := json.Unmarshal([]byte(strings.TrimSpace(frame)), &ev); err != nil {
		t.Fatalf("decode first command event %q: %v", frame, err)
	}
	if ev.Type != apiview.EventExecutionStart || ev.ExecutionID == "" {
		t.Fatalf("first command event = %+v, want execution_start", ev)
	}
}

func TestSSEHeartbeatStopsWithHandler(t *testing.T) {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/command", nil)

	stop := newSSE(c).start(c.Request.Context(), "exec-1", time.Millisecond)
	time.Sleep(5 * time.Millisecond)
	stop()
	before := rec.Body.String()
	time.Sleep(3 * time.Millisecond)

	if rec.Body.String() != before {
		t.Fatal("heartbeat wrote after cleanup returned")
	}
	var pings int
	for _, ev := range parseSSE(t, before) {
		if ev.Type == apiview.EventPing {
			pings++
		}
	}
	if pings < 2 {
		t.Fatalf("heartbeat pings = %d, want at least 2", pings)
	}
}

func TestCommandForegroundPreservesStdoutAndStderr(t *testing.T) {
	s := newTestServerWithBed(t)
	rec := do(t, s, "POST", "/command", strings.NewReader(`{"command":"printf out; printf err >&2; exit 7"}`),
		map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusOK {
		t.Fatalf("command = %d %s", rec.Code, rec.Body.String())
	}
	var stdout, stderr string
	var exitCode *int
	var result *apiview.ExecutionResult
	for _, ev := range parseSSE(t, rec.Body.String()) {
		switch ev.Type {
		case apiview.EventStdout:
			stdout += ev.Text
		case apiview.EventStderr:
			stderr += ev.Text
		case apiview.EventExecutionEnd:
			if ev.Result != nil {
				result = ev.Result
				exitCode = ev.Result.Process.ExitCode
			}
		}
	}
	if stdout != "out" || stderr != "err" || exitCode == nil || *exitCode != 7 {
		t.Fatalf("typed command output: stdout=%q stderr=%q exit=%v", stdout, stderr, exitCode)
	}
	if result == nil || result.ExecutorID == "" || result.ExecutorBackend != "local" {
		t.Fatalf("execution executor identity = %+v", result)
	}
}

func TestLostExecutorResultDoesNotExposeTransportError(t *testing.T) {
	payload := apiview.ExecutionResultFrom(bed.ExecutionResult{
		ExecutionID:     "exec-test",
		BedID:           "bed-test",
		ExecutorID:      "executor-test",
		ExecutorBackend: "supervisor",
		Process:         &executor.ProcessOutcome{Kind: executor.ProcessLost, Error: "executor executor-test lost", Detail: io.EOF.Error()},
		Cause:           bed.CauseExecutorLost,
	})
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(encoded), "EOF") || payload.Process.Error != "executor executor-test lost" {
		t.Fatalf("public lost result = %s", encoded)
	}
}

func TestSessionStatePersistsAcrossRuns(t *testing.T) {
	s := newTestServerWithBed(t)
	rec := do(t, s, "POST", "/session", strings.NewReader(`{}`), map[string]string{"Content-Type": "application/json"})
	if rec.Code != 200 {
		t.Fatalf("create session = %d %s", rec.Code, rec.Body.String())
	}
	var cr struct {
		SessionID string `json:"session_id"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &cr)
	if cr.SessionID == "" {
		t.Fatal("no session_id")
	}

	run := func(cmd string) []apiview.StreamEvent {
		rec := do(t, s, "POST", "/session/"+cr.SessionID+"/run",
			strings.NewReader(`{"command":`+jsonStr(cmd)+`}`),
			map[string]string{"Content-Type": "application/json"})
		if rec.Code != 200 {
			t.Fatalf("run %q = %d %s", cmd, rec.Code, rec.Body.String())
		}
		return parseSSE(t, rec.Body.String())
	}
	// Shell cwd starts at the bed workspace (host dir); use relative paths — the
	// /workspace virtual prefix is a file-API convenience, not a shell mount (v1).
	run("mkdir -p subdir && cd subdir")
	evs := run("pwd")
	joined := ""
	for _, ev := range evs {
		if ev.Type == apiview.EventStdout {
			joined += ev.Text
		}
	}
	if !strings.Contains(joined, "subdir") {
		t.Fatalf("cwd not preserved across runs: %q", joined)
	}
}

func TestBedIsolationAcrossHeader(t *testing.T) {
	s := newTestServerWithBed(t)
	createBedAndWait(t, s, "alice")
	createBedAndWait(t, s, "bob")
	// Write a file into bed "alice".
	up := func(bedID, path, content string) {
		var buf bytes.Buffer
		mw := multipart.NewWriter(&buf)
		_ = mw.WriteField("metadata", `{"path":"`+path+`"}`)
		fw, _ := mw.CreateFormFile("file", "f")
		_, _ = fw.Write([]byte(content))
		_ = mw.Close()
		rec := do(t, s, "POST", "/files/upload", &buf, map[string]string{
			"Content-Type": mw.FormDataContentType(),
			BedHeader:      bedID,
		})
		if rec.Code != 200 {
			t.Fatalf("upload bed=%s = %d %s", bedID, rec.Code, rec.Body.String())
		}
	}
	up("alice", "/tmp/workspace/secret.txt", "alice-data")

	// bob's bed must NOT see alice's file.
	rec := do(t, s, "GET", "/files/download?path=/tmp/workspace/secret.txt", nil, map[string]string{BedHeader: "bob"})
	if rec.Code != 404 {
		t.Fatalf("bob reading alice's file = %d (want 404)", rec.Code)
	}
	// alice still sees her own.
	rec = do(t, s, "GET", "/files/download?path=/tmp/workspace/secret.txt", nil, map[string]string{BedHeader: "alice"})
	if rec.Code != 200 || rec.Body.String() != "alice-data" {
		t.Fatalf("alice reading own file = %d %q", rec.Code, rec.Body.String())
	}
}

func TestBedsCRUD(t *testing.T) {
	s := newTestServerWithBed(t)
	rec := createBedAndWait(t, s, "conv-1")
	rec = do(t, s, "GET", "/v1/beds", nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "conv-1") {
		t.Fatalf("list beds = %d %s", rec.Code, rec.Body.String())
	}
	rec = do(t, s, "GET", "/v1/beds/conv-1", nil, nil)
	var detail struct {
		Generation int64 `json:"generation"`
		Activity   struct {
			Operations map[string]int `json:"operations"`
			Sessions   map[string]int `json:"sessions"`
		} `json:"activity"`
		Lifecycle *struct {
			LastInitialization *struct {
				Action string `json:"action"`
				Result string `json:"result"`
				Source string `json:"source"`
				Stages []struct {
					Name string `json:"name"`
				} `json:"stages"`
			} `json:"last_initialization"`
			LastPersist *struct {
				Trigger string `json:"trigger"`
			} `json:"last_persist"`
		} `json:"lifecycle"`
		Executor *struct {
			ID      string `json:"id"`
			Backend string `json:"backend"`
			State   string `json:"state"`
		} `json:"executor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode bed detail: %v", err)
	}
	if detail.Lifecycle == nil || detail.Lifecycle.LastInitialization == nil ||
		detail.Lifecycle.LastInitialization.Action != "initialize" ||
		detail.Lifecycle.LastInitialization.Result != "success" ||
		detail.Lifecycle.LastInitialization.Source != "fresh" ||
		len(detail.Lifecycle.LastInitialization.Stages) == 0 {
		t.Fatalf("bed detail initialization = %+v", detail.Lifecycle)
	}
	if detail.Generation != 0 || len(detail.Activity.Operations) != 0 {
		t.Fatalf("bed detail current state = generation %d activity %+v", detail.Generation, detail.Activity)
	}
	if detail.Executor != nil {
		t.Fatalf("unused bed unexpectedly has executor %+v", detail.Executor)
	}

	rec = do(t, s, "POST", "/v1/beds/conv-1/checkpoint", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("checkpoint bed = %d %s", rec.Code, rec.Body.String())
	}
	rec = do(t, s, "GET", "/v1/beds/conv-1", nil, nil)
	if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
		t.Fatalf("decode checkpointed bed detail: %v", err)
	}
	if detail.Generation != 1 || len(detail.Activity.Operations) != 0 ||
		detail.Lifecycle == nil || detail.Lifecycle.LastPersist == nil ||
		detail.Lifecycle.LastPersist.Trigger != "checkpoint" {
		t.Fatalf("checkpointed bed detail = %+v", detail)
	}

	rec = do(t, s, "DELETE", "/v1/beds/conv-1", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("delete bed = %d", rec.Code)
	}
	rec = do(t, s, "GET", "/v1/beds/conv-1", nil, nil)
	if rec.Code != 404 {
		t.Fatalf("get deleted bed = %d (want 404)", rec.Code)
	}
}

func TestCapabilities(t *testing.T) {
	s := newTestServerWithBed(t)
	rec := do(t, s, http.MethodGet, "/v1/status", nil, nil)
	var body struct {
		Capabilities map[string]any `json:"capabilities"`
		Subsystems   struct {
			Store struct {
				DefaultSync        string `json:"default_sync"`
				TransferInstanceID string `json:"transfer_instance_id"`
			} `json:"store"`
		} `json:"subsystems"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	caps := body.Capabilities
	if caps["bed_pillows"] != true || caps["network_policy"] != true || caps["volume_persistence"] != true || caps["transfer_syncs"] == nil {
		t.Fatalf("capabilities = %v", caps)
	}
	if body.Subsystems.Store.DefaultSync != "noop" || body.Subsystems.Store.TransferInstanceID == "" {
		t.Fatalf("missing store facts: %+v", body.Subsystems.Store)
	}
	// The former resource path is available as an ordinary Bed name.
	if rec := do(t, s, http.MethodGet, "/v1/beds/capabilities", nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unexpected capabilities route: %d", rec.Code)
	}
}

func TestCommandRejectsReservedEnvNamespace(t *testing.T) {
	s := newTestServerWithBed(t)
	rec := do(t, s, http.MethodPost, "/command",
		strings.NewReader(`{"command":"true","envs":{"BED_ID":"spoof"}}`),
		map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "reserved namespace") {
		t.Fatalf("reserved env = %d %s", rec.Code, rec.Body.String())
	}
}

func jsonStr(s string) string { b, _ := json.Marshal(s); return string(b) }

var _ = http.StatusOK

func TestMaxBedsBackpressure(t *testing.T) {
	root := t.TempDir()
	mgr, err := bed.NewManager(hostfacts.Collect(), root, "/bin/bash", isolation.New(hostfacts.Collect(), "shared", root), nil, 1, nil)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	s := NewServer(mgr)

	defer mgr.Close(t.Context())
	// First bed fills the only slot.
	rec := do(t, s, "POST", "/v1/beds", strings.NewReader(`{"id":"one","pillows":[{"name":"main","mounts":[{"volume":"workspace","path":"/workspace"}]}]}`), map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusAccepted {
		t.Fatalf("create one = %d %s", rec.Code, rec.Body.String())
	}
	// Second bed → 429 BED_LIMIT_EXCEEDED, whether via management API...
	rec = do(t, s, "POST", "/v1/beds", strings.NewReader(`{"id":"two","pillows":[{"name":"main","mounts":[{"volume":"workspace","path":"/workspace"}]}]}`), map[string]string{"Content-Type": "application/json"})
	if rec.Code != 429 || !strings.Contains(rec.Body.String(), "BED_LIMIT_EXCEEDED") || !strings.Contains(rec.Body.String(), `"cause":"resource"`) {
		t.Fatalf("create two = %d %s (want 429 BED_LIMIT_EXCEEDED)", rec.Code, rec.Body.String())
	}
	// Data access never attempts admission or creates a Bed.
	rec = do(t, s, "GET", "/files/info?path=/workspace", nil, map[string]string{BedHeader: "three"})
	if rec.Code != 404 {
		t.Fatalf("undeclared Bed access = %d (want 404)", rec.Code)
	}
	// Capacity is reported for scheduler placement.
	rec = do(t, s, "GET", "/healthz", nil, nil)
	var h map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &h)
	if h["max_beds"] != float64(1) {
		t.Fatalf("healthz max_beds = %v, want 1", h["max_beds"])
	}
	waitBedReady(t, s, "one")
}

func TestMaxPinnedBedsReportsPressureWithoutBackpressure(t *testing.T) {
	root := t.TempDir()
	mgr, err := bed.NewManager(hostfacts.Collect(), root, "/bin/bash", isolation.New(hostfacts.Collect(), "shared", root), nil, 3, nil)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if err := mgr.SetMaxPinnedBeds(1); err != nil {
		t.Fatalf("SetMaxPinnedBeds: %v", err)
	}
	s := NewServer(mgr)
	one, _ := declareTestBed(mgr, context.Background(), "one")
	_, _ = declareTestBed(mgr, context.Background(), "two")
	finish, err := mgr.BeginOperation(one, bed.OpExec, time.Minute)
	if err != nil {
		t.Fatalf("initialize one: %v", err)
	}
	// Capacity pressure never rejects a resident old guest.
	rec := do(t, s, http.MethodGet, "/files/info?path=/workspace", nil, map[string]string{BedHeader: "one"})
	if rec.Code != http.StatusOK || mgr.PinnedBedCount() != 1 {
		t.Fatalf("request on pinned bed = %d pinned=%d body=%s", rec.Code, mgr.PinnedBedCount(), rec.Body.String())
	}
	// The high watermark is reported for scheduling but never rejects work.
	rec = do(t, s, http.MethodGet, "/files/info?path=/workspace", nil, map[string]string{BedHeader: "two"})
	if rec.Code != http.StatusOK {
		t.Fatalf("work above pinned high watermark = %d %s", rec.Code, rec.Body.String())
	}
	rec = do(t, s, http.MethodPost, "/v1/beds/two/checkpoint", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("checkpoint two = %d %s", rec.Code, rec.Body.String())
	}
	// A completed read on another synced Bed leaves only the active operation pinned.
	if _, err := declareTestBed(mgr, t.Context(), "test-bed"); err != nil {
		t.Fatal(err)
	}
	rec = do(t, s, http.MethodGet, "/files/info?path=/workspace", nil, nil)
	if rec.Code != http.StatusOK || mgr.PinnedBedCount() != 1 {
		t.Fatalf("idle Bed during pinned pressure = %d pinned=%d body=%s", rec.Code, mgr.PinnedBedCount(), rec.Body.String())
	}

	rec = do(t, s, http.MethodGet, "/healthz", nil, nil)
	var health map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &health)
	if health["pinned_beds"] != float64(1) || health["max_pinned_beds"] != float64(1) || health["bed_pressure"] != true {
		t.Fatalf("health pinned capacity = %v", health)
	}
	rec = do(t, s, http.MethodGet, "/v1/status", nil, nil)
	var status struct {
		Instance struct {
			BedPressure bool `json:"bed_pressure"`
		} `json:"instance"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil || !status.Instance.BedPressure {
		t.Fatalf("Hostel bed pressure = %+v err=%v", status.Instance, err)
	}

	finish()
	rec = do(t, s, http.MethodGet, "/files/info?path=/workspace", nil, map[string]string{BedHeader: "two"})
	if rec.Code != http.StatusOK {
		t.Fatalf("admit two after release = %d %s", rec.Code, rec.Body.String())
	}
}

func TestCheckpointEndpointAndPersistenceReporting(t *testing.T) {
	root := t.TempDir()
	mgr, err := bed.NewManager(hostfacts.Collect(), root, "/bin/bash", isolation.New(hostfacts.Collect(), "shared", root), nil, 0, nil)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	s := NewServer(mgr)

	// Checkpoint an existing bed (noop backend → trivially succeeds).
	rec := createBedAndWait(t, s, "cp")
	rec = do(t, s, "POST", "/v1/beds/cp/checkpoint", nil, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"persistence":"noop"`) {
		t.Fatalf("checkpoint = %d %s", rec.Code, rec.Body.String())
	}
	// Unknown bed → runtime error, not a crash.
	rec = do(t, s, "POST", "/v1/beds/ghost/checkpoint", nil, nil)
	if rec.Code != 500 {
		t.Fatalf("checkpoint unknown bed = %d", rec.Code)
	}

	// healthz reports the backend.
	rec = do(t, s, "GET", "/healthz", nil, nil)
	if !strings.Contains(rec.Body.String(), `"persistence":"noop"`) {
		t.Fatalf("healthz missing persistence: %s", rec.Body.String())
	}
}

// /v1/beds is the scheduler's one-poll picture: instance capacity plus
// every local Bed — managed in-memory Beds and orphaned/legacy luggage.
func TestBedListAccountsForResidentBed(t *testing.T) {
	s := newTestServerWithBed(t)
	rec := do(t, s, http.MethodGet, "/v1/beds", nil, nil)
	var body struct {
		Instance struct {
			Status       string `json:"status"`
			OccupiedBeds int    `json:"occupied_beds"`
		} `json:"instance"`
		Beds []protocol.Bed `json:"beds"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		t.Fatalf("inventory: %d %s", rec.Code, rec.Body.String())
	}
	if body.Instance.Status != "retained" || body.Instance.OccupiedBeds != 1 || len(body.Beds) != 1 || body.Beds[0].Name != "test-bed" {
		t.Fatalf("resident Bed not accounted for: %s", rec.Body.String())
	}
}

func TestBedListEndpoint(t *testing.T) {
	s := newTestServer(t)
	s.mgr.SetBedIdleTTL(time.Minute)
	s.mgr.SetLuggageLimits(1000, 800)

	rec := createBedAndWait(t, s, "inv-live")
	rec = createBedAndWait(t, s, "inv-idle")
	rec = createBedAndWait(t, s, "inv-cold")
	if rec = do(t, s, "DELETE", "/v1/beds/inv-cold", nil, nil); rec.Code != 200 {
		t.Fatalf("evict cold = %d", rec.Code)
	}
	live, ok := s.mgr.Get("inv-live")
	if !ok {
		t.Fatal("inv-live bed missing")
	}
	finishOperation, err := s.mgr.BeginOperation(live, bed.OpControl, time.Minute)
	if err != nil {
		t.Fatalf("BeginOperation: %v", err)
	}
	defer finishOperation()

	rec = do(t, s, "GET", "/v1/beds", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("bed list = %d %s", rec.Code, rec.Body.String())
	}
	var body struct {
		Instance struct {
			Status           string         `json:"status"`
			Sync             string         `json:"sync"`
			OccupiedBeds     int            `json:"occupied_beds"`
			ResidentBeds     int            `json:"resident_beds"`
			MaxBeds          int            `json:"max_beds"`
			PinnedBeds       int            `json:"pinned_beds"`
			MaxPinnedBeds    int            `json:"max_pinned_beds"`
			PhaseCounts      map[string]int `json:"phase_counts"`
			ActivityCounts   map[string]int `json:"activity_counts"`
			RetainUntil      time.Time      `json:"retained_until"`
			LuggageHighBytes int64          `json:"luggage_high_bytes"`
		} `json:"instance"`
		Beds []protocol.Bed `json:"beds"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if body.Instance.Status != "retained" {
		t.Fatalf("instance status = %s, want retained (a bed is within its retention promise)", body.Instance.Status)
	}
	if body.Instance.Sync != "noop" || body.Instance.OccupiedBeds != 2 || body.Instance.ResidentBeds != 2 ||
		body.Instance.PinnedBeds != 1 ||
		body.Instance.ActivityCounts["active"] != 1 || body.Instance.ActivityCounts["idle"] != 1 ||
		body.Instance.PhaseCounts["resident"] != 2 || body.Instance.PhaseCounts["evicting"] != 0 ||
		body.Instance.PhaseCounts["purging"] != 0 || body.Instance.PhaseCounts["dormant"] != 0 ||
		body.Instance.RetainUntil.IsZero() ||
		body.Instance.LuggageHighBytes != 1000 {
		t.Fatalf("instance = %+v", body.Instance)
	}
	if want := live.RetainUntil(); !body.Instance.RetainUntil.Equal(want) {
		t.Fatalf("instance retained_until = %s, want max bed retention %s", body.Instance.RetainUntil, want)
	}
	statuses := map[string]string{}
	for _, b := range body.Beds {
		statuses[b.Name] = string(b.Status.Phase) + "/" + string(b.Status.Activity)
		if b.Name == "inv-live" && (b.LastActiveAt.IsZero() || b.RetainUntil.IsZero()) {
			t.Fatalf("inv-live lifecycle fields = %+v", b)
		}
		if b.Name == "inv-live" && !b.Pinned {
			t.Fatalf("active inventory bed should be pinned: %+v", b)
		}
	}
	if statuses["inv-live"] != "resident/active" || statuses["inv-idle"] != "resident/idle" {
		t.Fatalf("bed statuses = %v, want resident/active and resident/idle", statuses)
	}
	if _, ok := statuses["inv-cold"]; ok {
		t.Fatalf("normally evicted noop bed remained in inventory: %v", statuses)
	}

	// Evict every resident Bed. Noop follows the same lifecycle as a durable
	// Store; it simply has no snapshot to retain.
	finishOperation()
	for _, id := range []string{"inv-live", "inv-idle"} {
		if rec = do(t, s, "DELETE", "/v1/beds/"+id, nil, nil); rec.Code != 200 {
			t.Fatalf("evict %s = %d", id, rec.Code)
		}
	}
	rec = do(t, s, "GET", "/v1/beds", nil, nil)
	var released struct {
		Instance struct {
			Status string `json:"status"`
		} `json:"instance"`
		Beds []protocol.Bed `json:"beds"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &released); err != nil {
		t.Fatalf("unmarshal released: %v", err)
	}
	if released.Instance.Status != "releasable" || len(released.Beds) != 0 {
		t.Fatalf("instance after evicting all = status:%s beds:%+v, want releasable and empty inventory",
			released.Instance.Status, released.Beds)
	}
}

func TestDeleteEvictVsPurge(t *testing.T) {
	s := newTestServerWithBed(t)
	// Create, then default DELETE = evict (noop store: no snapshot, but 200).
	rec := createBedAndWait(t, s, "lifecycle")
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"activity":"idle"`) {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	rec = do(t, s, "DELETE", "/v1/beds/lifecycle", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("evict = %d %s", rec.Code, rec.Body.String())
	}
	// Purge an absent bed is idempotent (snapshot delete of missing key is OK).
	rec = do(t, s, "DELETE", "/v1/beds/lifecycle?purge=true", nil, nil)
	if rec.Code != 200 {
		t.Fatalf("purge = %d %s", rec.Code, rec.Body.String())
	}
	// Purge also ends a resident Bed identity.
	rec = do(t, s, "DELETE", "/v1/beds/test-bed?purge=true", nil, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("purge resident Bed = %d (want 200)", rec.Code)
	}
	if _, ok := s.mgr.Get("test-bed"); ok {
		t.Fatal("purged Bed remains resident")
	}
}

func TestDataRequestRequiresExplicitBed(t *testing.T) {
	s := newTestServerWithBed(t)
	for _, path := range []string{"/command", "/files/info?path=/workspace"} {
		method := http.MethodGet
		if strings.HasSuffix(path, "/command") {
			method = http.MethodPost
		}
		req := httptest.NewRequest(method, path, strings.NewReader(`{"command":"true"}`))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "Bed is required") {
			t.Fatalf("missing Bed %s: %d %s", path, rec.Code, rec.Body.String())
		}
	}
}
