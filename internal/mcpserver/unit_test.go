package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/NovaSeele/Seelegent/internal/api"
	"github.com/NovaSeele/Seelegent/internal/client"
	"github.com/NovaSeele/Seelegent/internal/config"
	"github.com/NovaSeele/Seelegent/internal/mcpserver"
)

// wantTools is the old tool list (inventory 02-interfaces §1.7–§1.23): names in order, required fields and
// property names. Written from the inventory, not from tools.json, so the two check each other.
var wantTools = []struct {
	name     string
	required []string
	props    string
}{
	{"delegate", []string{"prompt", "cwd"}, "prompt cwd title member backend provider model effort mode profile spec " +
		"task_ids gate lane force_lane allow_git verify after after_mode variants variant_specs judge deadline_minutes " +
		"wait_seconds wake_on_blocked"},
	// followup requires only task_id: force makes message optional (old C-B8).
	{"followup", []string{"task_id"}, "task_id message profile model effort task_ids gate lane force_lane allow_git " +
		"verify wait_seconds wake_on_blocked provider force member"},
	{"wait", []string{"task_ids"}, "task_ids wait_seconds any wake_on_blocked"},
	{"review", []string{"task_id", "verdict"}, "task_id verdict notes answer_objection rule"},
	{"cancel", []string{"task_id"}, "task_id wait_seconds"},
	{"task", []string{"task_id"}, "task_id steps full"},
	{"status", nil, "full"},
	{"memory", []string{"cwd", "action"}, "cwd action text"},
	{"profiles", []string{"action"}, "action cwd scope id role"},
	{"proof", []string{"action"}, "action cwd feature force run_id wait_seconds since"},
	{"members", nil, ""},
	{"meeting", []string{"action"}, "action meeting_id question title options context cwd attendees sealed max_rounds " +
		"estimate_only wait_seconds answers note decision rationale option items dissent_id outcome full"},
	{"consult", []string{"task_id", "member"}, "task_id member focus wait_seconds"},
	// issues declares wake_on_blocked, which its handler reads (old C-B20).
	{"issues", []string{"action"}, "action repo path name first_commit private key state title body decision reason " +
		"member backend model prompt gate lane question attendees options context ticket_id status draft " +
		"commit_message number shared_dirs extra wait_seconds wake_on_blocked full"},
	{"notes", []string{"action", "task_id"}, "action task_id note_id file line end_line side body extra wait_seconds " +
		"wake_on_blocked"},
	{"automations", []string{"action"}, "action id name cwd prompt every at weekday cron timezone member backend model " +
		"gate lane precheck min_remaining use_before_reset grace_minutes limit"},
	{"contest", []string{"action"}, "action contest_id winner wait_seconds full"},
}

// stub is a fake daemon API: handlers by "METHOD /path" (under /api/v1), and the bodies it received.
type stub struct {
	mu     sync.Mutex
	routes map[string]http.HandlerFunc
	bodies map[string][]byte
	uris   map[string]string
}

func newStub(t *testing.T, routes map[string]http.HandlerFunc) (*stub, *client.Client) {
	t.Helper()
	s := &stub{routes: routes, bodies: map[string][]byte{}, uris: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := r.Method + " " + strings.TrimPrefix(r.URL.Path, "/api/v1")
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		s.mu.Lock()
		s.bodies[key], s.uris[key] = body, r.URL.RequestURI()
		h := s.routes[key]
		s.mu.Unlock()
		if h == nil {
			reply(w, http.StatusNotFound, api.ErrorBody{Error: api.ErrorInfo{Code: api.CodeNotFound, Message: "no route " + key}})
			return
		}
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return s, client.New(srv.URL, srv.Client())
}

func (s *stub) body(t *testing.T, key string, out any) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := json.Unmarshal(s.bodies[key], out); err != nil {
		t.Fatalf("%s body %q: %v", key, s.bodies[key], err)
	}
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func answer(status int, v any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { reply(w, status, v) }
}

// waitAnswer answers POST /wait with one report per requested id.
func waitAnswer(status string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req api.WaitRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		res := api.WaitResult{Done: true, Woke: api.WokeDone, Tasks: []api.TaskSummary{}}
		for _, id := range req.IDs {
			res.Reports = append(res.Reports, api.TaskReport{TaskID: id, Status: status, FilesChanged: []string{}})
		}
		reply(w, http.StatusOK, res)
	}
}

// stubSession connects a server on c with a fixed folder and session environment.
func stubSession(t *testing.T, c *client.Client, edit func(*mcpserver.Options)) *mcp.ClientSession {
	t.Helper()
	o := mcpserver.Options{Daemon: fixedDaemon{c: c}, Version: "test", Port: 47831, Tiers: config.Defaults().Backends.Agy.Tiers,
		Getwd: func() (string, error) { return filepath.Join(t.TempDir(), "wd"), nil },
		Getenv: func(k string) string {
			return map[string]string{"SEELEGENT_SESSION": "lead-1", "CLAUDE_CODE_SESSION_ID": "ignored",
				"CLAUDE_CODE_HOST_SESSION_ID": "host-1"}[k]
		}}
	if edit != nil {
		edit(&o)
	}
	return connect(t, o)
}

func TestToolsList(t *testing.T) {
	_, c := newStub(t, nil)
	cs := stubSession(t, c, nil)
	res, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Tools) != len(wantTools) {
		t.Fatalf("%d tools, want %d", len(res.Tools), len(wantTools))
	}
	tiers := config.Defaults().Backends.Agy.Tiers
	byName := map[string]*mcp.Tool{}
	for _, tool := range res.Tools {
		byName[tool.Name] = tool
	}
	for _, want := range wantTools {
		tool := byName[want.name]
		if tool == nil {
			t.Fatalf("no tool %s", want.name)
		}
		var schema struct {
			Type       string                     `json:"type"`
			Required   []string                   `json:"required"`
			Properties map[string]json.RawMessage `json:"properties"`
		}
		data, _ := json.Marshal(tool.InputSchema)
		if err := json.Unmarshal(data, &schema); err != nil || schema.Type != "object" {
			t.Fatalf("%s schema %s: %v", tool.Name, data, err)
		}
		if !slices.Equal(schema.Required, want.required) {
			t.Errorf("%s required = %v, want %v", tool.Name, schema.Required, want.required)
		}
		var props []string
		for p := range schema.Properties {
			props = append(props, p)
		}
		wantProps := strings.Fields(want.props)
		slices.Sort(props)
		slices.Sort(wantProps)
		if !slices.Equal(props, wantProps) {
			t.Errorf("%s properties = %v, want %v", tool.Name, props, wantProps)
		}
		if mcpserver.Unavailable()[tool.Name] != strings.HasPrefix(tool.Description, "Not available in this version") {
			t.Errorf("%s description = %.60s", tool.Name, tool.Description)
		}
		if strings.Contains(string(data), "{{") {
			t.Errorf("%s has an unfilled placeholder", tool.Name)
		}
		// wake_on_blocked wakes on every state that needs the lead, not only blocked (M18 review G2).
		if raw, ok := schema.Properties["wake_on_blocked"]; ok {
			var p struct {
				Description string `json:"description"`
			}
			_ = json.Unmarshal(raw, &p)
			if !strings.Contains(p.Description, "question") || !strings.Contains(p.Description, "stalled") {
				t.Errorf("%s wake_on_blocked = %q, want questions and stalls named", tool.Name, p.Description)
			}
		}
	}
	// Shapes the old schema had: enums and oneOfs (spot checks), and the tier models in the model description.
	delegate := byName["delegate"]
	schema, _ := json.Marshal(delegate.InputSchema)
	for _, frag := range []string{`"enum":["agy","codex","claude"]`, `"enum":["full","plan"]`,
		`"enum":["low","medium","high","xhigh","max"]`, `"enum":[false]`, `"minimum":2`, `"maximum":5`,
		`"fast\" (` + tiers.Fast + `: lookups`} {
		if !strings.Contains(string(schema), frag) {
			t.Errorf("delegate schema lacks %s", frag)
		}
	}
	if !strings.HasPrefix(delegate.Description, "Hand an implementation task to a worker") ||
		!strings.HasSuffix(delegate.Description, "read gate.steps.") {
		t.Errorf("delegate description changed: %.80s", delegate.Description)
	}
	init := cs.InitializeResult()
	if init.ServerInfo.Name != "seelegent" || !strings.Contains(init.Instructions, "Live view: http://127.0.0.1:47831/") {
		t.Errorf("initialize = %+v", init)
	}
	var rule struct {
		Description string `json:"description"`
	}
	review, _ := json.Marshal(byName["review"].InputSchema)
	var rs struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	_ = json.Unmarshal(review, &rs)
	_ = json.Unmarshal(rs.Properties["rule"], &rule)
	if !strings.HasPrefix(rule.Description, "One line the workers of this project should always follow") ||
		!strings.Contains(rule.Description, "'Lessons from reviews'") {
		t.Errorf("review rule = %q", rule.Description)
	}
}

// TestReviewRule: review sends rule to the API only when given, and shows the lesson, warnings and the reminder.
func TestReviewRule(t *testing.T) {
	answerSum := api.TaskSummary{ID: "t1", Status: "done"}
	st, c := newStub(t, map[string]http.HandlerFunc{
		"POST /tasks/t1/review": func(w http.ResponseWriter, r *http.Request) {
			var req api.ReviewRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			sum := answerSum
			switch req.Rule {
			case "":
				sum.Reminder = "3 of the last 10 reviews in this project were rejected. If they share a cause, " +
					"pass rule to keep it in every brief."
			case "Run go vet.":
				sum.LessonSaved = true
			default:
				sum.Warnings = []string{"rule not saved: too large: project memory would be 70000 bytes"}
			}
			reply(w, http.StatusOK, sum)
		},
	})
	cs := stubSession(t, c, nil)

	// Without rule: the request is the old one, and the reminder is a Note line.
	var plain map[string]any
	sum := ok(t, cs, "review", map[string]any{"task_id": "t1", "verdict": "rejected", "notes": "n"}, &plain)
	var raw map[string]any
	st.body(t, "POST /tasks/t1/review", &raw)
	if _, has := raw["rule"]; has || raw["verdict"] != "rejected" || raw["notes"] != "n" {
		t.Fatalf("request without rule = %v", raw)
	}
	if plain["task_id"] != "t1" || plain["status"] != "done" || !strings.HasPrefix(plain["note"].(string), "3 of the") ||
		!strings.Contains(sum, "\nNote: 3 of the last 10 reviews") {
		t.Fatalf("review without rule = %v (%s)", plain, sum)
	}

	// With rule: it reaches the API trimmed, and the answer says it was kept.
	var saved map[string]any
	sum = ok(t, cs, "review", map[string]any{"task_id": "t1", "verdict": "accepted", "rule": "  Run go vet.\n"}, &saved)
	var req api.ReviewRequest
	st.body(t, "POST /tasks/t1/review", &req)
	if req.Rule != "Run go vet." || req.Verdict != "accepted" {
		t.Fatalf("request with rule = %+v", req)
	}
	if saved["lesson_saved"] != true || saved["note"] != nil ||
		!strings.Contains(sum, "Rule kept in the project's notes") || strings.Contains(sum, "Note:") {
		t.Fatalf("review with rule = %v (%s)", saved, sum)
	}

	// A rule the daemon could not save comes back as a Warning line; the review succeeded.
	var warned map[string]any
	sum = ok(t, cs, "review", map[string]any{"task_id": "t1", "verdict": "accepted", "rule": "Too much."}, &warned)
	if warned["lesson_saved"] != nil || !strings.Contains(sum, "\nWarning: rule not saved: too large") ||
		strings.Contains(sum, "Rule kept") {
		t.Fatalf("review with a rule not saved = %v (%s)", warned, sum)
	}
}

// TestDelegateRequest checks how delegate arguments map onto the API request.
func TestDelegateRequest(t *testing.T) {
	st, c := newStub(t, map[string]http.HandlerFunc{
		"POST /tasks": answer(http.StatusCreated, api.TaskSummary{ID: "t1", Status: api.StatusWaitingDeps}),
		"POST /wait":  waitAnswer("waiting_deps"),
	})
	var wd string
	cs := stubSession(t, c, func(o *mcpserver.Options) {
		wd = filepath.Join(t.TempDir(), "wd")
		o.Getwd = func() (string, error) { return wd, nil }
	})
	var rep api.TaskReport
	ok(t, cs, "delegate", map[string]any{"prompt": "p", "cwd": "sub", "mode": "full", "model": "fast",
		"gate": false, "lane": false, "allow_git": "true", "spec": "specs/001", "task_ids": []string{"T1"},
		"after": []string{"t0"}, "after_mode": "done", "force_lane": false, "verify": false}, &rep)
	var req map[string]any
	st.body(t, "POST /tasks", &req)
	want := map[string]any{"prompt": "p", "cwd": filepath.Join(wd, "sub"), "mode": "edit", "model": "fast",
		"gate": false, "noLane": true, "verify": false, "allowGit": true,
		"spec":  map[string]any{"dir": "specs/001", "taskIds": []any{"T1"}},
		"after": []any{"t0"}, "afterMode": "done", "session": map[string]any{"id": "lead-1", "hostId": "host-1", "lead": "claude"}}
	a, _ := json.Marshal(req)
	b, _ := json.Marshal(want)
	if !bytes.Equal(a, b) {
		t.Fatalf("delegate body\n %s\nwant\n %s", a, b)
	}
	var wreq api.WaitRequest
	st.body(t, "POST /wait", &wreq)
	if wreq.TimeoutSeconds != 0 || !wreq.Reports || wreq.WakeOnBlocked == nil || !*wreq.WakeOnBlocked ||
		!strings.Contains(st.uris["POST /wait"], "cwd=") {
		t.Fatalf("wait = %+v %s", wreq, st.uris["POST /wait"])
	}

	// Without after the default wait is 600 s; values are clamped to 0..3000.
	ok(t, cs, "delegate", map[string]any{"prompt": "p", "cwd": wd, "wait_seconds": 99999}, &rep)
	st.body(t, "POST /wait", &wreq)
	if wreq.TimeoutSeconds != 3000 {
		t.Fatalf("clamped wait = %d", wreq.TimeoutSeconds)
	}
	ok(t, cs, "delegate", map[string]any{"prompt": "p", "cwd": wd}, &rep)
	st.body(t, "POST /wait", &wreq)
	if wreq.TimeoutSeconds != 600 {
		t.Fatalf("default wait = %d", wreq.TimeoutSeconds)
	}
}

func TestArgumentErrors(t *testing.T) {
	st, c := newStub(t, map[string]http.HandlerFunc{
		"GET /tasks/t1":           answer(http.StatusOK, api.TaskDetail{TaskSummary: api.TaskSummary{ID: "t1"}}),
		"POST /tasks/t1/followup": answer(http.StatusOK, api.TaskSummary{ID: "t1"}),
		"POST /wait":              waitAnswer("done"),
	})
	cs := stubSession(t, c, nil)
	cases := []struct {
		tool string
		args map[string]any
		want string
	}{
		{"delegate", map[string]any{"cwd": "x"}, "prompt is required"},
		{"delegate", map[string]any{"prompt": "p"}, "cwd is required"},
		{"delegate", map[string]any{"prompt": "p", "cwd": "x", "mode": "yolo"}, `mode "yolo" must be full or plan`},
		{"delegate", map[string]any{"prompt": "p", "cwd": "x", "task_ids": []string{"T1"}}, "task_ids needs spec"},
		{"delegate", map[string]any{"prompt": "p", "cwd": "x", "wait_seconds": "soon"}, "invalid argument"},
		{"followup", map[string]any{"task_id": "t1"}, "message is required"},
		{"followup", map[string]any{"task_id": "t1", "message": "m", "provider": "deepseek"},
			`cannot change provider in followup (task has provider "none", requested "deepseek")`},
		{"wait", map[string]any{}, "task_ids is required"},
		{"memory", map[string]any{"cwd": "x", "action": "remove"}, "must be read, append or replace"},
		{"profiles", map[string]any{"action": "upsert", "role": "x"}, "role object is required"},
	}
	for _, tc := range cases {
		msg := fails(t, cs, tc.tool, tc.args)
		if !strings.HasPrefix(msg, "Seelegent error: ") || !strings.Contains(msg, tc.want) {
			t.Errorf("%s %v = %q, want %q", tc.tool, tc.args, msg, tc.want)
		}
	}
	// force makes the message optional.
	var rep api.TaskReport
	ok(t, cs, "followup", map[string]any{"task_id": "t1", "force": true, "wait_seconds": 0}, &rep)
	var req api.FollowupRequest
	st.body(t, "POST /tasks/t1/followup", &req)
	if !req.Force || req.Message != "" {
		t.Fatalf("forced followup = %+v", req)
	}
}

func TestDaemonErrors(t *testing.T) {
	_, c := newStub(t, map[string]http.HandlerFunc{
		"POST /tasks": answer(http.StatusNotImplemented, api.ErrorBody{Error: api.ErrorInfo{
			Code: api.CodeNotImplemented, Message: "this endpoint comes with a later milestone"}}),
		"POST /tasks/t1/review": answer(http.StatusConflict, api.ErrorBody{Error: api.ErrorInfo{
			Code: api.CodeBadState, Message: "task t1 is running", Details: map[string]any{"status": "running"}}}),
	})
	cs := stubSession(t, c, nil)
	if msg := fails(t, cs, "delegate", map[string]any{"prompt": "p", "cwd": "x"}); !strings.Contains(msg,
		"is not available in this version of Seelegent yet") {
		t.Fatalf("501 = %s", msg)
	}
	res := callTool(t, cs, "review", map[string]any{"task_id": "t1", "verdict": "accepted"})
	data, _ := json.Marshal(res.StructuredContent)
	if !res.IsError || text(res, 0) != "Seelegent error: task t1 is running" ||
		!strings.Contains(string(data), `"code":"bad_state"`) || !strings.Contains(string(data), `"status":"running"`) {
		t.Fatalf("409 = %s %s", text(res, 0), data)
	}

	bad := stubSession(t, c, func(o *mcpserver.Options) { o.ConfigErr = errors.New("config.json: bad JSON") })
	if msg := fails(t, bad, "status", nil); !strings.Contains(msg, "the settings cannot be read: config.json: bad JSON") {
		t.Fatalf("config error = %s", msg)
	}
	down := stubSession(t, c, func(o *mcpserver.Options) {
		o.Daemon = failingDaemon{err: client.ErrNotRunning}
	})
	res = callTool(t, down, "status", nil)
	data, _ = json.Marshal(res.StructuredContent)
	if !res.IsError || !strings.Contains(string(data), "daemon_unavailable") {
		t.Fatalf("daemon down = %s %s", text(res, 0), data)
	}
}

type failingDaemon struct{ err error }

func (f failingDaemon) Ensure(context.Context) (*client.Client, error) { return nil, f.err }
func (f failingDaemon) Find(context.Context) (*client.Client, error)   { return nil, f.err }

// flakyDaemon hands out the live daemon `skip` times (the server's own lookup at start), then a daemon that is gone,
// then fails `busy` times (-1: forever) with downErr (default: a busy probe), then hands out the live daemon. With
// stall set, each lookup after the dead daemon first takes that long (a daemon that is starting), or until ctx ends.
type flakyDaemon struct {
	dead, live *client.Client
	skip, busy int32
	downErr    error
	stall      time.Duration
	calls      atomic.Int32
}

// Find is Ensure: these tests lose the daemon without daemon_stopping, so the waits never call it.
func (f *flakyDaemon) Find(ctx context.Context) (*client.Client, error) { return f.Ensure(ctx) }

func (f *flakyDaemon) Ensure(ctx context.Context) (*client.Client, error) {
	n := f.calls.Add(1) - f.skip
	if n > 1 && f.stall > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(f.stall):
		}
	}
	switch {
	case n <= 0:
		return f.live, nil
	case n == 1:
		return f.dead, nil
	case f.busy < 0 || n <= 1+f.busy:
		if f.downErr != nil {
			return nil, f.downErr
		}
		return nil, &client.ForeignError{Port: 1, Timeout: 1500 * time.Millisecond}
	}
	return f.live, nil
}

// TestWaitRetriesBusyDaemon: while reconnecting, a daemon that does not answer its probe in time is retried until
// the wait's deadline, and no longer.
func TestWaitRetriesBusyDaemon(t *testing.T) {
	_, live := newStub(t, map[string]http.HandlerFunc{"POST /wait": waitAnswer("done")})
	deadSrv := httptest.NewServer(http.NotFoundHandler())
	dead := client.New(deadSrv.URL, nil)
	deadSrv.Close()
	session := func(fd *flakyDaemon, pause time.Duration) *mcp.ClientSession {
		cs := stubSession(t, live, func(o *mcpserver.Options) {
			o.Daemon = fd
			o.RetryPause = pause
		})
		for fd.calls.Load() < fd.skip { // the server's own lookup at start
			time.Sleep(5 * time.Millisecond)
		}
		return cs
	}
	fd := &flakyDaemon{dead: dead, live: live, skip: 1, busy: 3}
	cs := session(fd, 10*time.Millisecond)
	var rep api.TaskReport
	ok(t, cs, "wait", map[string]any{"task_ids": []string{"t1"}, "wait_seconds": 30}, &rep)
	if rep.Status != "done" || fd.calls.Load() != 6 {
		t.Fatalf("wait = %+v after %d ensures", rep, fd.calls.Load())
	}

	cs = session(&flakyDaemon{dead: dead, live: live, skip: 1, busy: -1}, 50*time.Millisecond)
	start := time.Now()
	msg := fails(t, cs, "wait", map[string]any{"task_ids": []string{"t1"}, "wait_seconds": 1})
	if d := time.Since(start); d < time.Second || d > 5*time.Second || !strings.Contains(msg, "busy or hung") {
		t.Fatalf("hung daemon: %s after %v", msg, d)
	}
}

// TestWaitRetriesNotRunning: while reconnecting, a daemon that is not running yet (being restarted) is looked for
// again until it is back, within the wait's deadline, and no longer.
func TestWaitRetriesNotRunning(t *testing.T) {
	_, live := newStub(t, map[string]http.HandlerFunc{"POST /wait": waitAnswer("done")})
	deadSrv := httptest.NewServer(http.NotFoundHandler())
	dead := client.New(deadSrv.URL, nil)
	deadSrv.Close()
	session := func(fd *flakyDaemon, pause time.Duration) *mcp.ClientSession {
		cs := stubSession(t, live, func(o *mcpserver.Options) {
			o.Daemon = fd
			o.RetryPause = pause
		})
		for fd.calls.Load() < fd.skip { // the server's own lookup at start
			time.Sleep(5 * time.Millisecond)
		}
		return cs
	}
	notRunning := fmt.Errorf("%w (nothing answers on 127.0.0.1:1)", client.ErrNotRunning)
	fd := &flakyDaemon{dead: dead, live: live, skip: 1, busy: 2, downErr: notRunning}
	cs := session(fd, 10*time.Millisecond)
	var rep api.TaskReport
	ok(t, cs, "wait", map[string]any{"task_ids": []string{"t1"}, "wait_seconds": 30}, &rep)
	if rep.Status != "done" || fd.calls.Load() != 5 {
		t.Fatalf("wait = %+v after %d ensures", rep, fd.calls.Load())
	}

	cs = session(&flakyDaemon{dead: dead, live: live, skip: 1, busy: -1, downErr: notRunning}, 50*time.Millisecond)
	start := time.Now()
	res := callTool(t, cs, "wait", map[string]any{"task_ids": []string{"t1"}, "wait_seconds": 1})
	data, _ := json.Marshal(res.StructuredContent)
	if d := time.Since(start); !res.IsError || d < time.Second || d > 5*time.Second ||
		!strings.Contains(string(data), "daemon_unavailable") {
		t.Fatalf("daemon never back: %s %s after %v", text(res, 0), data, d)
	}
}

// TestWaitKeepsDeadline: finding the daemon again after a restart counts against the wait's own time. A lookup that
// outlasts the wait is cut at its deadline (daemon_unavailable, not a context error), and a daemon found late gets
// only the rest of the time.
func TestWaitKeepsDeadline(t *testing.T) {
	st, live := newStub(t, map[string]http.HandlerFunc{"POST /wait": waitAnswer("done")})
	deadSrv := httptest.NewServer(http.NotFoundHandler())
	dead := client.New(deadSrv.URL, nil)
	deadSrv.Close()
	session := func(fd *flakyDaemon) *mcp.ClientSession {
		cs := stubSession(t, live, func(o *mcpserver.Options) {
			o.Daemon = fd
			o.RetryPause = 10 * time.Millisecond
		})
		for fd.calls.Load() < fd.skip { // the server's own lookup at start
			time.Sleep(5 * time.Millisecond)
		}
		return cs
	}

	// The daemon is back after 1.5 s of a 3 s wait: the wait asks the daemon for the remaining 2 s at most.
	cs := session(&flakyDaemon{dead: dead, live: live, skip: 1, stall: 1500 * time.Millisecond})
	start := time.Now()
	var rep api.TaskReport
	ok(t, cs, "wait", map[string]any{"task_ids": []string{"t1"}, "wait_seconds": 3}, &rep)
	var req api.WaitRequest
	st.body(t, "POST /wait", &req)
	if d := time.Since(start); rep.Status != "done" || req.TimeoutSeconds > 2 || d > 3500*time.Millisecond {
		t.Fatalf("late daemon: %+v, asked for %d s, after %v", rep, req.TimeoutSeconds, d)
	}

	// The lookup takes longer than the whole wait: the wait ends at its deadline.
	cs = session(&flakyDaemon{dead: dead, live: live, skip: 1, stall: 10 * time.Second})
	start = time.Now()
	res := callTool(t, cs, "wait", map[string]any{"task_ids": []string{"t1"}, "wait_seconds": 1})
	data, _ := json.Marshal(res.StructuredContent)
	if d := time.Since(start); !res.IsError || d < time.Second || d > 1500*time.Millisecond ||
		!strings.Contains(string(data), "daemon_unavailable") || strings.Contains(text(res, 0), "deadline exceeded") {
		t.Fatalf("lookup past the deadline: %s %s after %v", text(res, 0), data, d)
	}
}

// TestWaitSurvivesRestart: a wait whose daemon goes away finds it again and waits on (as the old client.js did).
func TestWaitSurvivesRestart(t *testing.T) {
	_, live := newStub(t, map[string]http.HandlerFunc{"POST /wait": waitAnswer("done")})
	deadSrv := httptest.NewServer(http.NotFoundHandler())
	dead := client.New(deadSrv.URL, nil)
	deadSrv.Close()
	fd := &flakyDaemon{dead: dead, live: live, skip: 1}
	cs := stubSession(t, live, func(o *mcpserver.Options) {
		o.Daemon = fd
		o.RetryPause = 10 * time.Millisecond
	})
	for fd.calls.Load() < fd.skip { // the server's own lookup at start
		time.Sleep(5 * time.Millisecond)
	}
	var rep api.TaskReport
	ok(t, cs, "wait", map[string]any{"task_ids": []string{"t1"}, "wait_seconds": 30}, &rep)
	if rep.Status != "done" || fd.calls.Load() != 3 {
		t.Fatalf("wait = %+v after %d ensures", rep, fd.calls.Load())
	}
}

// stoppingDaemon hands out a daemon that answers daemon_stopping; after that only Find may be called. Find fails
// with ErrNotRunning `gone` times (-1: always), then hands out back (a restarted daemon).
type stoppingDaemon struct {
	stopping     *client.Client
	back         *client.Client
	gone         int32
	finds        atomic.Int32
	ensuresAfter atomic.Int32
}

func (f *stoppingDaemon) Ensure(context.Context) (*client.Client, error) {
	if f.finds.Load() > 0 {
		f.ensuresAfter.Add(1)
	}
	return f.stopping, nil
}

func (f *stoppingDaemon) Find(context.Context) (*client.Client, error) {
	n := f.finds.Add(1)
	if f.gone < 0 || n <= f.gone {
		return nil, fmt.Errorf("%w (nothing answers on 127.0.0.1:1)", client.ErrNotRunning)
	}
	return f.back, nil
}

// TestWaitDaemonStopping: a daemon that answers a wait with daemon_stopping is only looked for again (never
// started): after a plain stop the wait ends with daemon_stopped at the end of the grace, and a daemon that comes
// back (a restart) carries the wait on.
func TestWaitDaemonStopping(t *testing.T) {
	_, stopping := newStub(t, map[string]http.HandlerFunc{"POST /wait": answer(http.StatusServiceUnavailable,
		api.ErrorBody{Error: api.ErrorInfo{Code: api.CodeDaemonStopping, Message: "the daemon is stopping"}})})
	_, back := newStub(t, map[string]http.HandlerFunc{"POST /wait": waitAnswer("done")})
	session := func(fd *stoppingDaemon) *mcp.ClientSession {
		return stubSession(t, stopping, func(o *mcpserver.Options) {
			o.Daemon = fd
			o.RetryPause = 20 * time.Millisecond
			o.StopGrace = 400 * time.Millisecond
		})
	}

	fd := &stoppingDaemon{stopping: stopping, back: back, gone: -1}
	cs := session(fd)
	start := time.Now()
	res := callTool(t, cs, "wait", map[string]any{"task_ids": []string{"t1"}, "wait_seconds": 30})
	data, _ := json.Marshal(res.StructuredContent)
	if d := time.Since(start); !res.IsError || !strings.Contains(string(data), `"daemon_stopped"`) ||
		!strings.Contains(text(res, 0), "keep running") || d > 5*time.Second {
		t.Fatalf("stopped = %s %s after %v", text(res, 0), data, d)
	}
	if fd.finds.Load() == 0 || fd.ensuresAfter.Load() != 0 {
		t.Fatalf("finds %d, ensures after the stop %d", fd.finds.Load(), fd.ensuresAfter.Load())
	}

	fd = &stoppingDaemon{stopping: stopping, back: back, gone: 3}
	cs = session(fd)
	var rep api.TaskReport
	ok(t, cs, "wait", map[string]any{"task_ids": []string{"t1"}, "wait_seconds": 30}, &rep)
	if rep.Status != "done" || fd.finds.Load() != 4 || fd.ensuresAfter.Load() != 0 {
		t.Fatalf("restart = %+v after %d finds, %d ensures", rep, fd.finds.Load(), fd.ensuresAfter.Load())
	}
}

// restartThenCrash: the daemon answers daemon_stopping, Find then finds the restarted daemon, which goes away
// without a word (a crash); after that only Ensure brings the daemon back.
type restartThenCrash struct {
	stopping, crashed, live *client.Client
	finds, ensuresAfter     atomic.Int32
}

func (f *restartThenCrash) Ensure(context.Context) (*client.Client, error) {
	if f.finds.Load() == 0 {
		return f.stopping, nil
	}
	f.ensuresAfter.Add(1)
	return f.live, nil
}

func (f *restartThenCrash) Find(context.Context) (*client.Client, error) {
	f.finds.Add(1)
	return f.crashed, nil
}

// TestWaitCrashAfterRestart: once a daemon is found again after daemon_stopping, the wait follows the normal rules:
// a connection lost without the code (a crash of the restarted daemon) goes through Ensure, not daemon_stopped.
func TestWaitCrashAfterRestart(t *testing.T) {
	_, stopping := newStub(t, map[string]http.HandlerFunc{"POST /wait": answer(http.StatusServiceUnavailable,
		api.ErrorBody{Error: api.ErrorInfo{Code: api.CodeDaemonStopping, Message: "the daemon is stopping"}})})
	_, live := newStub(t, map[string]http.HandlerFunc{"POST /wait": waitAnswer("done")})
	crashedSrv := httptest.NewServer(http.NotFoundHandler())
	crashed := client.New(crashedSrv.URL, nil)
	crashedSrv.Close()
	fd := &restartThenCrash{stopping: stopping, crashed: crashed, live: live}
	cs := stubSession(t, stopping, func(o *mcpserver.Options) {
		o.Daemon = fd
		o.RetryPause = 20 * time.Millisecond
		o.StopGrace = 200 * time.Millisecond
	})
	var rep api.TaskReport
	ok(t, cs, "wait", map[string]any{"task_ids": []string{"t1"}, "wait_seconds": 30}, &rep)
	if rep.Status != "done" || fd.finds.Load() != 1 || fd.ensuresAfter.Load() != 1 {
		t.Fatalf("crash after restart = %+v after %d finds, %d ensures", rep, fd.finds.Load(), fd.ensuresAfter.Load())
	}
}

// TestTaskSteps: steps=N shows the newest N tool steps (old B6 showed the oldest).
func TestTaskSteps(t *testing.T) {
	ev := func(seq int64, name, out string) client.RawEvent {
		data, _ := json.Marshal(map[string]any{"kind": "tool_result", "tool": map[string]any{"name": name,
			"state": "done", "input": map[string]any{"path": name}, "output": out}})
		return client.RawEvent{Seq: seq, Type: api.EventWorker, Data: data}
	}
	msg, _ := json.Marshal(map[string]any{"kind": "message", "text": "hi"})
	st, c := newStub(t, map[string]http.HandlerFunc{
		"GET /tasks/t1/report": answer(http.StatusOK, api.TaskReport{TaskID: "t1", Status: "done", FilesChanged: []string{}}),
		"GET /tasks/t1/events": answer(http.StatusOK, client.EventPage{Items: []client.RawEvent{ev(1, "a", "x"),
			{Seq: 2, Type: api.EventWorker, Data: msg}, ev(3, "b", strings.Repeat("y", 900)), ev(4, "c", "z")}}),
	})
	cs := stubSession(t, c, nil)
	var got struct {
		TaskID string `json:"task_id"`
		Steps  []struct {
			Tool   string          `json:"tool"`
			Params json.RawMessage `json:"params"`
			Output string          `json:"output"`
		} `json:"recent_steps"`
	}
	ok(t, cs, "task", map[string]any{"task_id": "t1", "steps": 2}, &got)
	if len(got.Steps) != 2 || got.Steps[0].Tool != "b" || got.Steps[1].Tool != "c" || len(got.Steps[0].Output) != 800 ||
		compact(got.Steps[1].Params) != `{"path":"c"}` {
		t.Fatalf("steps = %+v", got)
	}
	if !strings.Contains(st.uris["GET /tasks/t1/events"], "tail=2000") {
		t.Fatalf("events uri = %s", st.uris["GET /tasks/t1/events"])
	}
}

func TestStatusQuota(t *testing.T) {
	acc := api.Account{ID: "a1", Backend: "codex", Kind: "isolated", Label: "codex 1", Status: api.AccountOK,
		Busy: 1, Quota: api.QuotaSnapshot{Groups: []api.Group{
			{Name: "Codex", Windows: []api.QuotaWindow{{Window: "5h", Remaining: 0.8}, {Window: "weekly", Remaining: 0.35}}},
			{Name: "Codex gpt-5", Windows: []api.QuotaWindow{{Window: "5h", Remaining: 0.5}}}}}}
	agy := api.Account{ID: "a2", Backend: "agy", Kind: "api-key", Label: "agy 1", Status: api.AccountOK, KeyHint: "…abcd",
		Resting: true, RestingUntil: "2026-11-07T10:00:00.000Z", Quota: api.QuotaSnapshot{Groups: []api.Group{
			{Name: "Gemini Models", Windows: []api.QuotaWindow{{Window: "5h", Remaining: 0.25}, {Window: "weekly", Remaining: 1}}}}}}
	blocked := api.TaskSummary{ID: "t2", Title: "B", Status: api.StatusDone,
		Attention: &api.Attention{State: api.AttentionBlocked, Reason: "question"}}
	_, c := newStub(t, map[string]http.HandlerFunc{
		"GET /accounts": answer(http.StatusOK, []api.Account{acc, agy}),
		"GET /tasks": func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("status") != "" {
				reply(w, http.StatusOK, api.TaskPage{Items: []api.TaskSummary{{ID: "t1", Title: "A", Status: api.StatusRunning}}})
				return
			}
			reply(w, http.StatusOK, api.TaskPage{Items: []api.TaskSummary{blocked}})
		},
		"GET /backends": answer(http.StatusInternalServerError, api.ErrorBody{Error: api.ErrorInfo{Code: api.CodeInternal}}),
	})
	cs := stubSession(t, c, nil)
	var out struct {
		Accounts []map[string]any `json:"accounts"`
		Active   []map[string]any `json:"active_tasks"`
		Backends []any            `json:"backends"`
	}
	ok(t, cs, "status", nil, &out)
	a0, a1 := out.Accounts[0], out.Accounts[1]
	if a0["gemini5h"] != nil || line(a0["remaining"]) != `{"5h":50,"weekly":35}` || a0["running"] != float64(1) {
		t.Fatalf("codex account = %v", a0)
	}
	if a1["gemini5h"] != float64(25) || a1["geminiWeekly"] != float64(100) || a1["auth"] != "api-key" ||
		a1["keyHint"] != "…abcd" || a1["resting"] != true {
		t.Fatalf("agy account = %v", a1)
	}
	if len(out.Active) != 2 || out.Active[0]["id"] != "t2" || out.Active[0]["reason"] != "question" ||
		out.Active[1]["reason"] != nil || out.Backends != nil {
		t.Fatalf("active = %v backends %v", out.Active, out.Backends)
	}
}

// TestStatusOmitsEmail: neither slim nor full status includes an account's signed-in email.
func TestStatusOmitsEmail(t *testing.T) {
	acc := api.Account{ID: "a1", Backend: "agy", Kind: "isolated", Label: "Work", Status: api.AccountOK,
		Email: "secret@example.com"}
	_, c := newStub(t, map[string]http.HandlerFunc{
		"GET /accounts": answer(http.StatusOK, []api.Account{acc}),
		"GET /tasks":    answer(http.StatusOK, api.TaskPage{Items: []api.TaskSummary{}}),
		"GET /backends": answer(http.StatusOK, []api.Backend{}),
	})
	cs := stubSession(t, c, nil)
	for name, args := range map[string]map[string]any{"slim": nil, "full": {"full": true}} {
		res := callTool(t, cs, "status", args)
		if res.IsError {
			t.Fatalf("%s status failed: %s", name, text(res, 0))
		}
		raw, _ := json.Marshal(res)
		if strings.Contains(string(raw), "secret@example.com") {
			t.Fatalf("%s status leaked email: %s", name, raw)
		}
	}
	var full struct {
		Accounts []api.Account `json:"accounts"`
	}
	ok(t, cs, "status", map[string]any{"full": true}, &full)
	if len(full.Accounts) != 1 || full.Accounts[0].ID != "a1" || full.Accounts[0].Email != "" {
		t.Fatalf("full accounts = %+v", full.Accounts)
	}
}

// TestStatusModelPerTask: an API-key account whose provider has no tier models is marked "model per task", and the
// summary names each such provider once, so the lead passes model in delegate.
func TestStatusModelPerTask(t *testing.T) {
	budget := 200.0
	perTask := func(id, provider string) api.Account {
		return api.Account{ID: id, Backend: "claude", Kind: "api-key", Label: id, Status: api.AccountOK, KeyHint: "…abcd",
			Provider: provider, ModelPerTask: true, TestResult: api.TestNotTested, SpendSource: api.SpendCLI,
			SpentUSD: 0.155, SpentTokens: 1200, BudgetUSD: &budget, BudgetState: api.BudgetOK}
	}
	tiered := api.Account{ID: "a3", Backend: "claude", Kind: "api-key", Label: "a3", Status: api.AccountOK,
		KeyHint: "…wxyz", Provider: "zai", TestResult: api.TestOK, SpendSource: api.SpendNone, SpentUSD: 3,
		SpentTokens: 50, BudgetUSD: &budget, BudgetState: api.BudgetUnknown}
	_, c := newStub(t, map[string]http.HandlerFunc{
		"GET /accounts": answer(http.StatusOK, []api.Account{perTask("a1", "anthropic"), perTask("a2", "anthropic"), tiered}),
		"GET /tasks":    answer(http.StatusOK, api.TaskPage{Items: []api.TaskSummary{}}),
		"GET /backends": answer(http.StatusOK, []api.Backend{}),
	})
	cs := stubSession(t, c, nil)
	var out struct {
		Accounts []map[string]any `json:"accounts"`
	}
	sum := ok(t, cs, "status", nil, &out)
	if len(out.Accounts) != 3 || out.Accounts[0]["modelPerTask"] != true || out.Accounts[0]["testResult"] != "not_tested" ||
		out.Accounts[2]["modelPerTask"] != nil || out.Accounts[2]["testResult"] != "ok" {
		t.Fatalf("accounts = %v", out.Accounts)
	}
	// Spend per API-key account: the dollar amount only from a trusted source, tokens and the budget always.
	a0, a2 := out.Accounts[0], out.Accounts[2]
	if a0["spentUsd"] != 0.155 || a0["budgetUsd"] != float64(200) || a0["budgetState"] != "ok" ||
		a0["spendSource"] != "cli" || a2["spentUsd"] != nil || a2["spentTokens"] != float64(50) ||
		a2["budgetState"] != "unknown" {
		t.Fatalf("spend = %v / %v", a0, a2)
	}
	if !strings.Contains(sum, "Model per task (pass model in delegate): provider anthropic.") ||
		strings.Count(sum, "anthropic") != 1 || strings.Contains(sum, "zai") {
		t.Fatalf("summary = %q", sum)
	}
}

// TestWorkerGuard: with SEELEGENT_WORKER=1 the server refuses mutating calls itself, with the old text and without
// calling the daemon, and lets read calls through to the daemon (which stays the authority).
func TestWorkerGuard(t *testing.T) {
	var calls atomic.Int32
	count := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { calls.Add(1); h(w, r) }
	}
	_, c := newStub(t, map[string]http.HandlerFunc{
		"GET /memory":  count(answer(http.StatusOK, api.Memory{Cwd: "p", Text: "notes"})),
		"GET /roles":   count(answer(http.StatusOK, api.RoleList{Items: []api.Role{}})),
		"POST /wait":   count(waitAnswer("done")),
		"POST /tasks":  count(answer(http.StatusOK, api.TaskSummary{ID: "t1"})),
		"POST /memory": count(answer(http.StatusOK, api.Memory{})),
	})
	cs := stubSession(t, c, func(o *mcpserver.Options) {
		o.Getenv = func(k string) string {
			if k == "SEELEGENT_WORKER" {
				return "1"
			}
			return ""
		}
	})
	refused := []struct {
		name string
		args map[string]any
	}{
		{"delegate", map[string]any{"prompt": "p", "cwd": "C:\\p"}},
		{"followup", map[string]any{"task_id": "t1", "message": "m"}},
		{"review", map[string]any{"task_id": "t1", "verdict": "accepted"}},
		{"cancel", map[string]any{"task_id": "t1"}},
		{"memory", map[string]any{"action": "append", "cwd": "C:\\p", "text": "x"}},
		{"profiles", map[string]any{"action": "delete", "id": "r"}},
		{"meeting", map[string]any{"action": "open"}},
		{"contest", map[string]any{}},
	}
	for _, r := range refused {
		res := callTool(t, cs, r.name, r.args)
		if !res.IsError || text(res, 0) != "Seelegent is not available inside a Seelegent worker." {
			t.Errorf("%s = %s", r.name, text(res, 0))
		}
		data, _ := json.Marshal(res.StructuredContent)
		if !strings.Contains(string(data), `"code":"forbidden"`) || !strings.Contains(string(data), `"caller":"worker"`) {
			t.Errorf("%s structured = %s", r.name, data)
		}
	}
	if n := calls.Load(); n != 0 {
		t.Fatalf("refused calls reached the daemon %d times", n)
	}

	var mem map[string]any
	ok(t, cs, "memory", map[string]any{"action": "read", "cwd": "C:\\p"}, &mem)
	var roles []any
	ok(t, cs, "profiles", map[string]any{"action": "list"}, &roles)
	var rep map[string]any
	ok(t, cs, "wait", map[string]any{"task_ids": []string{"t1"}, "wait_seconds": 1}, &rep)
	if n := calls.Load(); n != 3 {
		t.Fatalf("read calls reached the daemon %d times, want 3", n)
	}
	// A read action is checked like any call, not refused.
	if msg := fails(t, cs, "meeting", map[string]any{"action": "status"}); !strings.Contains(msg, "meeting_id is required") {
		t.Fatalf("meeting status = %s", msg)
	}
}

// TestGateOptions: gate (commands, true, false), lane (paths, false), verify and force_lane reach the daemon in both
// delegate and followup, and so does member.
func TestGateOptions(t *testing.T) {
	var calls atomic.Int32
	st, c := newStub(t, map[string]http.HandlerFunc{
		"POST /tasks": func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			answer(http.StatusOK, api.TaskSummary{ID: "t1"})(w, r)
		},
		"GET /tasks/t1": answer(http.StatusOK, api.TaskDetail{TaskSummary: api.TaskSummary{ID: "t1"}}),
		"POST /tasks/t1/followup": func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			answer(http.StatusOK, api.TaskSummary{ID: "t1"})(w, r)
		},
		"POST /wait": waitAnswer("done"),
	})
	cs := stubSession(t, c, nil)
	options := []struct {
		name string
		args map[string]any
		want string
	}{
		{"lane", map[string]any{"lane": []string{"src/**"}}, `"lane":["src/**"]`},
		{"no lane", map[string]any{"lane": false}, `"noLane":true`},
		{"verify", map[string]any{"verify": true}, `"verify":true`},
		{"force_lane", map[string]any{"force_lane": true}, `"forceLane":true`},
		{"gate", map[string]any{"gate": "go test ./..."}, `"gateCommands":["go test ./..."]`},
		{"gate list", map[string]any{"gate": []string{"go vet ./...", "go test ./..."}},
			`"gateCommands":["go vet ./...","go test ./..."]`},
		{"gate true", map[string]any{"gate": true}, `"gate":true`},
		{"gate false", map[string]any{"gate": false}, `"gate":false`},
		{"member", map[string]any{"member": "m1"}, `"member":"m1"`},
	}
	for _, opt := range options {
		for tool, key := range map[string]string{"delegate": "POST /tasks", "followup": "POST /tasks/t1/followup"} {
			args := map[string]any{"prompt": "p", "cwd": `C:\p`, "wait_seconds": 0}
			if tool == "followup" {
				args = map[string]any{"task_id": "t1", "message": "m", "wait_seconds": 0}
			}
			maps.Copy(args, opt.args)
			var rep any
			ok(t, cs, tool, args, &rep)
			st.mu.Lock()
			body := string(st.bodies[key])
			st.mu.Unlock()
			if !strings.Contains(body, opt.want) {
				t.Errorf("%s with %s: body %s, want %s", tool, opt.name, body, opt.want)
			}
		}
	}
	if calls.Load() == 0 {
		t.Fatal("no call reached the daemon")
	}
	// A followup's empty gate list clears the lead's commands: it reaches the daemon as an empty list, and a gate
	// left out sends nothing.
	for _, c := range []struct {
		gate any
		want string
		in   bool
	}{{[]string{}, `"gateCommands":[]`, true}, {nil, `"gateCommands"`, false}} {
		args := map[string]any{"task_id": "t1", "message": "m", "wait_seconds": 0}
		if c.gate != nil {
			args["gate"] = c.gate
		}
		var rep any
		ok(t, cs, "followup", args, &rep)
		st.mu.Lock()
		body := string(st.bodies["POST /tasks/t1/followup"])
		st.mu.Unlock()
		if strings.Contains(body, c.want) != c.in {
			t.Errorf("followup with gate %v: body %s", c.gate, body)
		}
	}
}

// TestDelegateAnnouncesTask: the new task's id reaches the host before the wait, as a progress notification and a
// log message, so a host that cancels the wait still has it.
func TestDelegateAnnouncesTask(t *testing.T) {
	_, c := newStub(t, map[string]http.HandlerFunc{
		"POST /tasks": answer(http.StatusOK, api.TaskSummary{ID: "t42", Status: api.StatusQueued}),
		"POST /wait": func(_ http.ResponseWriter, r *http.Request) {
			<-r.Context().Done() // the host cancels the wait
		},
	})
	srv, err := mcpserver.New(mcpserver.Options{Daemon: fixedDaemon{c: c}, Version: "test", Port: 47831,
		Getwd: func() (string, error) { return t.TempDir(), nil }, Getenv: func(string) string { return "" }})
	if err != nil {
		t.Fatal(err)
	}
	st, ct := mcp.NewInMemoryTransports()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { _ = srv.Run(ctx, st) }()
	progress, logged := make(chan string, 4), make(chan string, 4)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "0"}, &mcp.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, r *mcp.ProgressNotificationClientRequest) {
			progress <- r.Params.Message
		},
		//nolint:staticcheck // the logging feature is deprecated in 2026-07-28 but still delivered
		LoggingMessageHandler: func(_ context.Context, r *mcp.LoggingMessageRequest) {
			data, _ := json.Marshal(r.Params.Data)
			logged <- string(data)
		},
	}).Connect(t.Context(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	params := &mcp.CallToolParams{Name: "delegate", Arguments: map[string]any{"prompt": "p", "cwd": `C:\p`},
		Meta: mcp.Meta{"progressToken": "tok", mcp.MetaKeyLogLevel: "info"}} //nolint:staticcheck // as above
	callCtx, stop := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { _, err := cs.CallTool(callCtx, params); done <- err }()
	select {
	case msg := <-progress:
		if !strings.Contains(msg, "t42") {
			t.Fatalf("progress = %q", msg)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no progress notification")
	}
	select {
	case data := <-logged:
		if !strings.Contains(data, `"task_id":"t42"`) {
			t.Fatalf("log = %s", data)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no log message")
	}
	stop()
	if err := <-done; err == nil {
		t.Fatal("the cancelled delegate returned no error")
	}
}

// lockedBuffer is a log sink the SDK's goroutines may write to.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestQuietSDKLog: the SDK's Info lines (session start and end) stay out of the log; the server's own lines stay.
func TestQuietSDKLog(t *testing.T) {
	var logs lockedBuffer
	_, c := newStub(t, nil)
	cs := stubSession(t, c, func(o *mcpserver.Options) {
		o.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	})
	fails(t, cs, "meeting", map[string]any{})
	_ = cs.Close()
	time.Sleep(100 * time.Millisecond)
	out := logs.String()
	if !strings.Contains(out, "mcp: tool error") {
		t.Fatalf("the server's own line is missing:\n%s", out)
	}
	for _, sdk := range []string{"server run start", "session connected", "session ended", "session initialized"} {
		if strings.Contains(out, sdk) {
			t.Errorf("SDK line %q logged:\n%s", sdk, out)
		}
	}
}

func compact(raw json.RawMessage) string {
	var b bytes.Buffer
	_ = json.Compact(&b, raw)
	return b.String()
}

// TestProofTool: the proof actions map onto the proof routes; run with wait_seconds polls until the run ends; cwd
// defaults to the server's folder; missing arguments fail before any call.
func TestProofTool(t *testing.T) {
	var polls atomic.Int32
	st, c := newStub(t, map[string]http.HandlerFunc{
		"GET /proof/index":  answer(http.StatusOK, api.ProofIndex{RepoRoot: `C:\p`, Features: []api.ProofFeature{{Dir: "specs/001"}}}),
		"GET /proof/matrix": answer(http.StatusOK, api.ProofMatrix{Feature: "specs/001", Counts: api.ProofCounts{Proven: 2}}),
		"POST /proof/run":   answer(http.StatusAccepted, api.ProofRun{ID: "r1", State: api.RunRunning}),
		"GET /proof/runs/r1": func(w http.ResponseWriter, r *http.Request) {
			state := api.RunRunning
			if polls.Add(1) >= 2 {
				state = api.RunRed
			}
			answer(http.StatusOK, api.ProofRun{ID: "r1", State: state, Counts: api.ProofRunCounts{Red: 1}, Total: 1})(w, r)
		},
		"POST /proof/runs/r1/cancel": answer(http.StatusOK, api.ProofRun{ID: "r1", State: api.RunCancelled}),
		"GET /proof/stats":           answer(http.StatusOK, api.ProofStats{Tasks: 3}),
		"GET /lanes":                 answer(http.StatusOK, api.LanesView{Mode: "warn", Claims: []api.LaneClaim{}}),
		"GET /contention":            answer(http.StatusOK, api.ContentionView{WindowHours: 24}),
	})
	cs := stubSession(t, c, func(o *mcpserver.Options) {
		o.Getwd = func() (string, error) { return `C:\p`, nil }
	})
	var ix api.ProofIndex
	ok(t, cs, "proof", map[string]any{"action": "index"}, &ix)
	if len(ix.Features) != 1 || !strings.Contains(st.uris["GET /proof/index"], "cwd=C%3A%5Cp") {
		t.Fatalf("index = %+v %s", ix, st.uris["GET /proof/index"])
	}
	var m api.ProofMatrix
	ok(t, cs, "proof", map[string]any{"action": "matrix", "feature": "specs/001"}, &m)
	if m.Counts.Proven != 2 || !strings.Contains(st.uris["GET /proof/matrix"], "feature=specs%2F001") {
		t.Fatalf("matrix = %+v %s", m, st.uris["GET /proof/matrix"])
	}
	var run api.ProofRun
	ok(t, cs, "proof", map[string]any{"action": "run", "force": true, "wait_seconds": 30}, &run)
	if run.State != api.RunRed || polls.Load() < 2 {
		t.Fatalf("run = %+v after %d polls", run, polls.Load())
	}
	var req api.ProofRunRequest
	st.body(t, "POST /proof/run", &req)
	if !req.Force || req.Cwd != `C:\p` {
		t.Fatalf("run request = %+v", req)
	}
	// Without wait_seconds the started run comes back at once.
	before := polls.Load()
	ok(t, cs, "proof", map[string]any{"action": "run"}, &run)
	if run.State != api.RunRunning || polls.Load() != before {
		t.Fatalf("run without wait = %+v", run)
	}
	ok(t, cs, "proof", map[string]any{"action": "cancel_run", "run_id": "r1"}, &run)
	if run.State != api.RunCancelled {
		t.Fatalf("cancel_run = %+v", run)
	}
	var stats api.ProofStats
	ok(t, cs, "proof", map[string]any{"action": "stats", "since": "2026-01-01T00:00:00Z"}, &stats)
	if stats.Tasks != 3 || !strings.Contains(st.uris["GET /proof/stats"], "since=2026") {
		t.Fatalf("stats = %+v %s", stats, st.uris["GET /proof/stats"])
	}
	var lanes api.LanesView
	ok(t, cs, "proof", map[string]any{"action": "lanes"}, &lanes)
	var cont api.ContentionView
	ok(t, cs, "proof", map[string]any{"action": "contention"}, &cont)
	if lanes.Mode != "warn" || cont.WindowHours != 24 {
		t.Fatalf("lanes = %+v, contention = %+v", lanes, cont)
	}
	for args, want := range map[string]string{"matrix": "feature is required", "run_status": "run_id is required",
		"cancel_run": "run_id is required", "explode": "unknown proof action"} {
		if msg := fails(t, cs, "proof", map[string]any{"action": args}); !strings.Contains(msg, want) {
			t.Errorf("proof %s = %q, want %q", args, msg, want)
		}
	}
}
