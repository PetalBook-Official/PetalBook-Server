package api_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"petalbook.app/server/internal/api"
)

// PUT …/remote answers as the connection goes: 200 or its error within the time
// given, 202 with the job beyond it (docs/api.md "Jobs").

func jobOfAnswer(t *testing.T, r result) map[string]any {
	t.Helper()
	j, ok := r.body["job"].(map[string]any)
	if !ok {
		t.Fatalf("no job in %s", r.raw)
	}
	return j
}

func TestAConnectionThatIsDoneInTimeAnswersTheRemote(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	eachAccounts(t, remoteOpts(n, []string{"*"}, true), func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		olive := a.addUser("olive", pw, "member")
		mei := a.addUser("mei", pw, "member")
		max := a.addUser("max", pw, "member")
		sid := olive.do("POST", "/api/spaces", map[string]any{"name": "Notes"}).want(t, 201, "").body["id"].(string)
		olive.adds(t, sid, "mei", "editor")
		base := "/api/spaces/" + sid + "/remote"
		olive.do("GET", base+"/job", nil).want(t, 404, "no_connect")
		olive.do("POST", base+"/job/retry", nil).want(t, 404, "no_connect")

		// A first try that fails is answered as it always was, and is a job.
		n.refuse(true)
		body := connectBody(bareRemote(t))
		olive.do("PUT", base, body).want(t, 503, "unavailable")
		r := olive.do("GET", base+"/job", nil).want(t, 200, "")
		j := jobOfAnswer(t, r)
		// Which repository it was for, for those who manage the space only.
		if j["address"] != body["url"] || j["branch"] != "main" {
			t.Fatalf("%s", r.raw)
		}
		for _, x := range root.do("GET", "/api/admin/jobs?kind=remote.connect", nil).want(t, 200, "").body["items"].([]any) {
			if x := x.(map[string]any); x["address"] != nil || x["branch"] != nil {
				t.Fatalf("%v", x)
			}
		}
		if j["state"] != "failed" || j["code"] != "remote_refused" || j["retryable"] == true || j["kind"] != "remote.connect" {
			t.Fatalf("%s", r.raw)
		}
		olive.do("POST", base+"/job/retry", nil).want(t, 409, "conflict")
		n.refuse(false)

		a.clock.Advance(time.Second) // the latest job is by the time it was made
		n.set(true)
		olive.do("PUT", base, connectBody(bareRemote(t))).want(t, 503, "unavailable")
		r = olive.do("GET", base+"/job", nil).want(t, 200, "")
		if j := jobOfAnswer(t, r); j["code"] != "remote_unavailable" || j["retryable"] != true {
			t.Fatalf("%s", r.raw)
		}
		if strings.Contains(r.raw, secretToken) || strings.Contains(r.raw, "Could not resolve") {
			t.Fatalf("%s", r.raw)
		}
		n.set(false)
		a.clock.Advance(time.Second)
		got := olive.do("POST", base+"/job/retry", nil).want(t, 200, "")
		if got.body["url"] == nil {
			t.Fatalf("%s", got.raw)
		}
		r = olive.do("GET", base+"/job", nil).want(t, 200, "")
		j = jobOfAnswer(t, r)
		if j["state"] != "done" || j["step"] != "switch" || j["started"] == nil || strings.Contains(r.raw, secretToken) {
			t.Fatalf("%s", r.raw)
		}
		olive.do("POST", base+"/job/retry", nil).want(t, 409, "conflict")
		// Those who neither asked nor manage the space are told of none.
		mei.do("GET", base+"/job", nil).want(t, 404, "not_found")
		max.do("GET", base+"/job", nil).want(t, 404, "not_found")
	})
}

func TestAConnectionThatTakesLongerAnswersItsJob(t *testing.T) {
	t.Parallel()
	n := &netSwitch{}
	o := remoteOpts(n, []string{"*"}, true)
	o.api = func(o *api.Options) { o.ConnectAnswer = 50 * time.Millisecond }
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "Notes"}).want(t, 201, "").body["id"].(string)
		root.do("POST", "/api/spaces/"+sid+"/pages", map[string]any{"meta": map[string]any{"title": "Doc"}, "body": "v1\n"}).want(t, 201, "")
		base := "/api/spaces/" + sid + "/remote"
		hold, reached := make(chan struct{}), make(chan struct{}, 1)
		n.mu.Lock()
		n.hold, n.reached = hold, reached
		n.mu.Unlock()
		r := root.do("PUT", base, connectBody(bareRemote(t))).want(t, 202, "")
		j := jobOfAnswer(t, r)
		if j["kind"] != "remote.connect" || j["subject"] != sid || strings.Contains(r.raw, secretToken) {
			t.Fatalf("%s", r.raw)
		}
		<-reached
		r = root.do("GET", base+"/job", nil).want(t, 200, "")
		if j := jobOfAnswer(t, r); j["state"] != "running" || j["step"] != "upload" {
			t.Fatalf("%s", r.raw)
		}
		root.do("PUT", base, connectBody(bareRemote(t))).want(t, 409, "busy")
		list := root.do("GET", "/api/admin/jobs?kind=remote.connect", nil).want(t, 200, "")
		if !strings.Contains(list.raw, `"kind":"remote.connect"`) || strings.Contains(list.raw, secretToken) {
			t.Fatalf("%s", list.raw)
		}
		close(hold)
		deadline := time.Now().Add(20 * time.Second)
		for jobOfAnswer(t, root.do("GET", base+"/job", nil).want(t, 200, ""))["state"] != "done" {
			if time.Now().After(deadline) {
				t.Fatal("not done")
			}
			time.Sleep(20 * time.Millisecond)
		}
		root.do("GET", base, nil).want(t, 200, "")
	})
}

// A connection that fails after it was answered with its job says there that the
// space can begin again, and the retry takes the word.
func TestAJobSaysThatTheSpaceCanBeginAgain(t *testing.T) {
	t.Parallel()
	o := remoteOpts(&netSwitch{}, []string{"*"}, true)
	eachAccounts(t, o, func(t *testing.T, a *acc) {
		root := a.setup("root", pw)
		sid := root.do("POST", "/api/spaces", map[string]any{"name": "Notes"}).want(t, 201, "").body["id"].(string)
		base := "/api/spaces/" + sid + "/remote"
		root.do("PUT", base, connectBody(bareRemote(t))).want(t, 200, "")
		q := a.st.Q()
		failed := func(again bool) {
			t.Helper()
			detail := `[{"id":"` + sid + `","error":"x","code":"history_incomplete"}]`
			if again {
				detail = strings.Replace(detail, `"}]`, `","startAgain":true}]`, 1)
			}
			if _, err := q.Exec(context.Background(), `UPDATE jobs SET state = 'failed', failed = ? WHERE kind = 'remote.connect' AND subject = ?`, detail, sid); err != nil {
				t.Fatal(err)
			}
		}
		for _, again := range []bool{true, false} {
			failed(again)
			j := jobOfAnswer(t, root.do("GET", base+"/job", nil).want(t, 200, ""))
			if j["retryable"] != true || (j["startAgain"] == true) != again {
				t.Fatalf("%v", j)
			}
		}
		// Its repository answers, so nothing is given up: the word arrived.
		root.do("POST", base+"/job/retry", map[string]any{"startAgain": "yes"}).want(t, 400, "invalid")
	})
}
