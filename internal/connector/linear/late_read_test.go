package linear

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"agent-relay/internal/connector"
	"agent-relay/internal/db"
	"agent-relay/internal/models"
)

// AGT-9 (d3e03000): Linear answers a read with the state it had when the read
// began. The relay task may have moved since, and our own write may still be on
// its way or have failed: neither may take the task backwards, while a move made
// by hand in Linear always counts.

// lateLinear is a fake Linear holding one issue, i-1, whose state our writes move.
type lateLinear struct {
	mu         sync.Mutex
	state      string // id of the issue's workflow state
	failWrites bool   // refuse issueUpdate
	loseAnswer bool   // apply issueUpdate, then answer with an error
	failStates bool   // refuse to list the workflow states
	comments   int
	writes     []string
	parent     bool   // the issue has a parent, i-2, listed after it
	onRead     func() // runs once, after the state was read and before the answer leaves
	onWrite    func() // runs once, instead of the next issueUpdate, which then fails
}

var lateStates = map[string]string{
	"td":  `{"id":"td","name":"Todo","type":"unstarted"}`,
	"ip":  `{"id":"ip","name":"In Progress","type":"started"}`,
	"rev": `{"id":"rev","name":"In Review","type":"started"}`,
	"dn":  `{"id":"dn","name":"Done","type":"completed"}`,
}

func (l *lateLinear) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	raw, _ := io.ReadAll(r.Body)
	var req struct {
		Query     string         `json:"query"`
		Variables map[string]any `json:"variables"`
	}
	_ = json.Unmarshal(raw, &req)
	switch {
	case strings.Contains(req.Query, "IssueUpdate"):
		l.mu.Lock()
		onWrite := l.onWrite
		l.onWrite = nil
		l.mu.Unlock()
		if onWrite != nil {
			onWrite()
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.failWrites {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		l.state, _ = req.Variables["stateId"].(string)
		l.writes = append(l.writes, l.state)
		if l.loseAnswer {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		writeData(w, `{"issueUpdate":{"success":true}}`)
	case strings.Contains(req.Query, "CommentCreate"):
		l.mu.Lock()
		defer l.mu.Unlock()
		l.comments++
		writeData(w, `{"commentCreate":{"success":true}}`)
	case strings.Contains(req.Query, "TeamOpenIssues"):
		l.mu.Lock()
		state, onRead, parent := l.state, l.onRead, l.parent
		l.onRead = nil
		l.mu.Unlock()
		if onRead != nil {
			onRead()
		}
		nodes := ""
		if state != "dn" {
			nodes = lateIssue("i-1", state, "")
			if parent {
				nodes = lateIssue("i-1", state, `"parent":{"id":"i-2"},`) + "," + lateIssue("i-2", "td", "")
			}
		}
		writeData(w, `{"issues":{"pageInfo":{"hasNextPage":false,"endCursor":""},"nodes":[`+nodes+`]}}`)
	case strings.Contains(req.Query, "states"):
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.failStates {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		writeData(w, `{"teams":{"nodes":[{"states":{"nodes":[`+
			lateStates["td"]+`,`+lateStates["ip"]+`,`+lateStates["rev"]+`,`+lateStates["dn"]+`]}}]}}`)
	default:
		writeData(w, `{}`)
	}
}

func lateIssue(id, state, parent string) string {
	return `{"id":"` + id + `","identifier":"SYN-1","number":1,"title":"t","url":"u",` + parent + `"state":` + lateStates[state] +
		`,"project":{"id":"proj-1","name":"p"},"labels":{"nodes":[]}}`
}

// set changes the fake under its lock.
func (l *lateLinear) set(change func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	change()
}

func (l *lateLinear) snapshot() (state string, writes int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state, len(l.writes)
}

// lateRelay is a relay with its poll wired to lateLinear, restartable on the
// same database file.
type lateRelay struct {
	t      *testing.T
	linear *lateLinear
	path   string
	db     *db.DB
	c      *Connector
	wakes  int
}

func newLateRelay(t *testing.T) *lateRelay {
	t.Helper()
	r := &lateRelay{t: t, linear: &lateLinear{state: "td"}, path: filepath.Join(t.TempDir(), "late.db")}
	srv := httptest.NewServer(r.linear)
	t.Cleanup(srv.Close)
	r.open(srv.URL)
	t.Cleanup(func() { _ = r.db.Close() })
	r.db.SetSetting("linear_routing", `{"proj-1":"dev-a"}`)
	return r
}

func (r *lateRelay) open(url string) {
	r.t.Helper()
	database, err := db.NewTestDB(r.path)
	if err != nil {
		r.t.Fatalf("NewTestDB: %v", err)
	}
	r.db, r.c = database, newTestConn(r.t, database)
	r.c.gql.url = url
	r.c.SetEventSink(func(connector.TaskEvent) { r.wakes++ })
}

func (r *lateRelay) restart() {
	r.t.Helper()
	if err := r.db.Close(); err != nil {
		r.t.Fatalf("close: %v", err)
	}
	r.open(r.c.gql.url)
}

func (r *lateRelay) poll() {
	r.t.Helper()
	if _, err := r.c.ReconcileCycle(r.c.project); err != nil {
		r.t.Fatalf("ReconcileCycle: %v", err)
	}
}

func (r *lateRelay) task() *models.Task {
	r.t.Helper()
	task, err := r.db.GetTaskByLinearIssueID(r.c.project, "i-1")
	if err != nil || task == nil {
		r.t.Fatalf("mirror = %v, %v", task, err)
	}
	return task
}

// move is one relay transition made by the holder, without its write to Linear.
func (r *lateRelay) move(status string) {
	r.t.Helper()
	id := r.task().ID
	var err error
	switch status {
	case "accepted":
		_, err = r.db.ClaimTask(id, "dev-a", r.c.project)
	case "in-progress":
		_, err = r.db.StartTask(id, "dev-a", r.c.project)
	case "in-review":
		_, err = r.db.ReviewTask(id, "dev-a", r.c.project)
	case "blocked":
		_, err = r.db.BlockTask(id, "dev-a", r.c.project, nil)
	case "done":
		_, err = r.db.CompleteTask(id, "dev-a", r.c.project, nil)
	}
	if err != nil {
		r.t.Fatalf("move to %s: %v", status, err)
	}
}

// movePush is move followed by its write to Linear, which may fail.
func (r *lateRelay) movePush(status string) error {
	r.t.Helper()
	r.move(status)
	return r.c.PushStatus("i-1", status, "")
}

func (r *lateRelay) mustMovePush(statuses ...string) {
	r.t.Helper()
	for _, s := range statuses {
		if err := r.movePush(s); err != nil {
			r.t.Fatalf("push %s: %v", s, err)
		}
	}
}

func (r *lateRelay) want(when, status string, wakes int) {
	r.t.Helper()
	if got := r.task().Status; got != status {
		r.t.Errorf("%s: status = %q, want %q", when, got, status)
	}
	if r.wakes != wakes {
		r.t.Errorf("%s: wakes = %d, want %d", when, r.wakes, wakes)
	}
}

// The agent starts, or submits, while a read is under way. The read answers with
// the state from before, whether our write landed meanwhile or is still to come.
func TestLateLinearRead_KeepsTheTask(t *testing.T) {
	for _, tc := range []struct {
		name   string
		before []string
		move   string
	}{
		{"started, read still Todo", []string{"accepted"}, "in-progress"},
		{"in review, read still In Progress", []string{"accepted", "in-progress"}, "in-review"},
	} {
		for _, pushed := range []bool{true, false} {
			name := tc.name + ", write still to come"
			if pushed {
				name = tc.name + ", write landed"
			}
			t.Run(name, func(t *testing.T) {
				r := newLateRelay(t)
				r.poll()
				r.mustMovePush(tc.before...)
				var held *models.Task
				r.linear.set(func() {
					r.linear.onRead = func() {
						if pushed {
							r.mustMovePush(tc.move)
						} else {
							r.move(tc.move)
						}
						held = r.task()
					}
				})
				r.poll()

				r.want("after the late read", tc.move, 0)
				got := r.task()
				if *got.LeaseHolder != "dev-a" || got.LeaseGeneration != held.LeaseGeneration || *got.LeaseExpiresAt != *held.LeaseExpiresAt {
					t.Errorf("holder/generation/expiry = %q/%d/%q, want %q/%d/%q", *got.LeaseHolder, got.LeaseGeneration,
						*got.LeaseExpiresAt, *held.LeaseHolder, held.LeaseGeneration, *held.LeaseExpiresAt)
				}

				if !pushed {
					if err := r.c.PushStatus("i-1", tc.move, ""); err != nil {
						t.Fatal(err)
					}
				}
				r.poll()
				r.want("after the next read", tc.move, 0)
			})
		}
	}
}

// The task moved before the read, and its write to Linear lands during it. The
// read answers with the state from before a write that is already confirmed.
func TestLateLinearRead_WriteLandsDuringTheRead(t *testing.T) {
	for _, tc := range []struct {
		before []string
		move   string
	}{
		{[]string{"accepted"}, "in-progress"},
		{[]string{"accepted", "in-progress"}, "in-review"},
	} {
		t.Run(tc.move, func(t *testing.T) {
			r := newLateRelay(t)
			r.poll()
			r.mustMovePush(tc.before...)
			r.move(tc.move)
			r.linear.set(func() {
				r.linear.onRead = func() {
					if err := r.c.PushStatus("i-1", tc.move, ""); err != nil {
						t.Error(err)
					}
				}
			})
			r.poll()
			r.want("after the late read", tc.move, 0)
			r.poll()
			r.want("after the next read", tc.move, 0)
			if _, writes := r.linear.snapshot(); writes != len(tc.before) {
				t.Errorf("writes = %d, want %d: one for each status Linear shows", writes, len(tc.before))
			}
		})
	}
}

// A ticket put back by hand counts, even before any read saw our own write, and
// even when the relay restarted in between.
func TestLateLinearRead_MoveByHandCounts(t *testing.T) {
	for _, tc := range []struct {
		to, status string
		wakes      int
	}{{"td", "pending", 0}, {"ip", "in-progress", 1}} {
		for _, seen := range []bool{true, false} {
			for _, restart := range []bool{true, false} {
				t.Run(strings.Join([]string{tc.status, onOff("write seen", seen), onOff("restart", restart)}, ", "), func(t *testing.T) {
					r := newLateRelay(t)
					r.poll()
					r.mustMovePush("accepted", "in-progress", "in-review")
					if seen {
						r.poll()
					}
					r.linear.set(func() { r.linear.state = tc.to })
					if restart {
						r.restart()
					}
					r.poll()
					r.want("after the move by hand", tc.status, tc.wakes)
					r.poll()
					r.want("one read later", tc.status, tc.wakes)
				})
			}
		}
	}
}

func onOff(what string, on bool) string {
	if on {
		return what
	}
	return "no " + what
}

// A move made by hand while the task is parked waits for the unpark, also when
// the same read links the task to a parent it had not seen before.
func TestLateLinearRead_MoveByHandDuringAPark(t *testing.T) {
	r := newLateRelay(t)
	r.poll()
	id := r.task().ID
	if _, err := r.db.ParkTask(r.c.project, id, "lead", "wait", db.ParkUntilFounder, ""); err != nil {
		t.Fatal(err)
	}
	r.linear.set(func() { r.linear.state, r.linear.parent = "ip", true })
	r.poll()
	r.want("parked", "pending", 0)
	if r.task().ParentTaskID == nil {
		t.Error("the parent link is missing")
	}
	if _, err := r.db.UnparkTask(r.c.project, id, "lead"); err != nil {
		t.Fatal(err)
	}
	r.poll()
	r.want("unparked", "in-progress", 1)
}

// Our write failed for good: the task keeps its status, wakes nobody, and a
// later read writes it again, after a relay restart too.
func TestLateLinearRead_FailedWriteIsMadeAgain(t *testing.T) {
	for _, tc := range []struct {
		before     []string
		move, want string // want is the Linear state the write asks for
	}{
		{[]string{"accepted"}, "in-progress", "ip"},
		{[]string{"accepted", "in-progress"}, "in-review", "rev"},
		{[]string{"accepted", "in-progress", "in-review"}, "done", "dn"},
	} {
		t.Run(tc.move, func(t *testing.T) {
			r := newLateRelay(t)
			r.poll()
			r.mustMovePush(tc.before...)
			r.linear.set(func() { r.linear.failWrites = true })
			if err := r.movePush(tc.move); err == nil {
				t.Fatal("the write succeeded, want it refused")
			}
			r.poll()
			r.want("write refused", tc.move, 0)

			r.restart()
			r.linear.set(func() { r.linear.failWrites = false })
			r.poll()
			r.want("write accepted again", tc.move, 0)
			state, writes := r.linear.snapshot()
			if state != tc.want {
				t.Errorf("Linear state = %q, want %q", state, tc.want)
			}
			r.poll()
			if _, again := r.linear.snapshot(); again != writes {
				t.Errorf("one read later: %d write(s), want still %d", again, writes)
			}
		})
	}
}

// The workflow states cannot be listed: nothing is said in Linear, where a
// "no matching state" comment would be false, and a later read writes the status.
func TestLateLinearRead_UnknownStatesAreNoAnswer(t *testing.T) {
	r := newLateRelay(t)
	r.poll()
	r.mustMovePush("accepted")
	r.linear.set(func() { r.linear.failStates = true })
	if err := r.movePush("in-progress"); err == nil {
		t.Error("the write succeeded, want an error")
	}
	r.poll()
	r.linear.set(func() {
		if r.linear.comments != 0 {
			t.Errorf("%d comment(s) posted, want 0", r.linear.comments)
		}
		r.linear.failStates = false
	})
	r.poll()
	r.want("states listed again", "in-progress", 0)
	if state, _ := r.linear.snapshot(); state != "ip" {
		t.Errorf("Linear state = %q, want ip", state)
	}
}

// Two writes land in the wrong order: the next read puts the last status back in
// Linear instead of taking the task back.
func TestLateLinearRead_WritesInTheWrongOrder(t *testing.T) {
	r := newLateRelay(t)
	r.poll()
	r.move("accepted")
	r.move("in-progress")
	r.move("in-review")
	for _, status := range []string{"in-review", "in-progress"} {
		if err := r.c.PushStatus("i-1", status, ""); err != nil {
			t.Fatal(err)
		}
	}
	r.poll()
	r.want("after the next read", "in-review", 0)
	if state, _ := r.linear.snapshot(); state != "rev" {
		t.Errorf("Linear state = %q, want rev", state)
	}
}

// The relay is killed while its write is on its way: the relay started next makes it.
func TestLateLinearRead_KilledDuringTheWrite(t *testing.T) {
	r := newLateRelay(t)
	r.poll()
	r.mustMovePush("accepted")
	r.move("in-progress")
	sent, release, ended := make(chan struct{}), make(chan struct{}), make(chan struct{})
	r.linear.set(func() {
		r.linear.onWrite = func() {
			close(sent)
			<-release
		}
	})
	killedDB, killed := r.db, r.c
	go func() {
		defer close(ended)
		_ = killed.PushStatus("i-1", "in-progress", "")
	}()
	<-sent
	r.open(killed.gql.url)
	r.poll()
	r.want("next relay", "in-progress", 0)
	if state, _ := r.linear.snapshot(); state != "ip" {
		t.Errorf("Linear state = %q, want ip", state)
	}
	close(release)
	<-ended
	_ = killedDB.Close()
}

// A move by hand made after our write failed wins: it is applied, not overwritten.
func TestLateLinearRead_MoveByHandBeatsAFailedWrite(t *testing.T) {
	r := newLateRelay(t)
	r.poll()
	r.mustMovePush("accepted", "in-progress")
	r.linear.set(func() { r.linear.failWrites = true })
	if err := r.movePush("in-review"); err == nil {
		t.Fatal("the write succeeded, want it refused")
	}
	r.linear.set(func() { r.linear.failWrites, r.linear.state = false, "td" })
	_, before := r.linear.snapshot()
	r.poll()
	r.poll()
	r.want("after the move by hand", "pending", 0)
	if state, writes := r.linear.snapshot(); state != "td" || writes != before {
		t.Errorf("Linear state/writes = %q/%d, want td/%d", state, writes, before)
	}
}

// While the task is parked, a write that failed is not made again: the issue may
// have been moved by hand meanwhile, and that move counts after the unpark.
func TestLateLinearRead_FailedWriteWaitsForTheUnpark(t *testing.T) {
	r := newLateRelay(t)
	r.poll()
	id := r.task().ID
	r.linear.set(func() { r.linear.failWrites = true })
	if err := r.c.PushStatus("i-1", "in-review", ""); err == nil {
		t.Fatal("the write succeeded, want it refused")
	}
	if _, err := r.db.ParkTask(r.c.project, id, "lead", "wait", db.ParkUntilFounder, ""); err != nil {
		t.Fatal(err)
	}
	r.linear.set(func() { r.linear.failWrites, r.linear.state = false, "ip" })
	r.poll()
	r.want("parked", "pending", 0)
	if state, writes := r.linear.snapshot(); state != "ip" || writes != 0 {
		t.Errorf("parked: Linear state/writes = %q/%d, want ip/0", state, writes)
	}
	if _, err := r.db.UnparkTask(r.c.project, id, "lead"); err != nil {
		t.Fatal(err)
	}
	r.poll()
	r.want("unparked", "in-progress", 1)
}

// Linear applied our write but its answer was lost: the state we find there is
// ours, not a move by hand, so the task it already left behind is not pulled back.
func TestLateLinearRead_LostAnswerIsNotAMoveByHand(t *testing.T) {
	r := newLateRelay(t)
	r.poll()
	r.mustMovePush("accepted")
	r.linear.set(func() { r.linear.loseAnswer = true })
	if err := r.movePush("in-progress"); err == nil {
		t.Fatal("the write was answered, want the answer lost")
	}
	r.linear.set(func() {
		r.linear.loseAnswer = false
		r.linear.onRead = func() { r.move("in-review") }
	})
	r.poll()
	r.want("submitted while the read was under way", "in-review", 0)

	if err := r.c.PushStatus("i-1", "in-review", ""); err != nil {
		t.Fatal(err)
	}
	r.linear.set(func() { r.linear.state = "ip" })
	r.poll()
	r.want("sent back by hand", "in-progress", 1)
}

// A blocked task of a team without a Blocked state stays blocked: Linear still
// says In Progress because we could not write anything else there.
func TestLateLinearRead_KeepsABlockedTask(t *testing.T) {
	r := newLateRelay(t)
	r.poll()
	r.mustMovePush("accepted", "in-progress", "blocked")
	r.poll()
	r.want("after a read", "blocked", 0)
}

// A webhook sent before our own write is late too.
func TestLateLinearRead_WebhookSentBeforeOurWrite(t *testing.T) {
	r := newLateRelay(t)
	r.poll()
	r.mustMovePush("accepted", "in-progress")
	sent := time.Now().UnixMilli()
	time.Sleep(2 * time.Millisecond)
	r.mustMovePush("in-review")

	iss := baseIssue()
	iss["id"] = "i-1"
	iss["project"] = map[string]any{"id": "proj-1", "name": "p"}
	iss["state"] = map[string]any{"id": "ip", "name": "In Progress", "type": "started"}
	ingest := func(ts int64) int {
		t.Helper()
		body := issueFixture("update", ts, "human-1", iss, map[string]any{"stateId": "td"})
		events, err := r.c.Ingest(body, sign(testSecret, body))
		if err != nil {
			t.Fatal(err)
		}
		return len(events)
	}
	if n := ingest(sent); n != 0 {
		t.Errorf("late webhook: %d wake(s), want 0", n)
	}
	r.want("late webhook", "in-review", 0)

	time.Sleep(2 * time.Millisecond)
	if n := ingest(time.Now().UnixMilli()); n != 1 {
		t.Errorf("sent back by hand: %d wake(s), want 1", n)
	}
	r.want("sent back by hand", "in-progress", 0)
}
