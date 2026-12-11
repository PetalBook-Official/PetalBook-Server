package github_test

import (
	"net/http"
	"testing"
	"time"

	"petalbook.app/server/internal/store"
	"petalbook.app/server/internal/store/storetest"
)

func deviceHarness(t *testing.T, st *store.Store) *harness {
	t.Helper()
	h := newHarness(t, st)
	h.configure()
	h.user("u1", "ada")
	h.user("u2", "bob")
	h.f.AddUser("ada")
	h.f.AddUser("bob")
	return h
}

func TestDeviceFlowConnectsTheCallersOwnAccount(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		h := deviceHarness(t, st)
		start, err := h.svc.StartDevice(ctx, "u1")
		if err != nil || start.UserCode == "" || start.VerificationURI == "" || start.Interval != 5 || start.ExpiresIn != 900 {
			t.Fatalf("%+v %v", start, err)
		}
		// Nothing is stored while GitHub waits for the person.
		poll, err := h.svc.PollDevice(ctx, "u1")
		if err != nil || poll.Done || poll.Interval != 5 {
			t.Fatalf("waiting: %+v %v", poll, err)
		}
		if _, err := store.GetRepoLink(ctx, h.st.Q(), "github", "u1"); err == nil {
			t.Fatal("a link before the approval")
		}
		h.f.DeviceApprove(start.UserCode, "ada")
		h.clk.Advance(6 * time.Second)
		poll, err = h.svc.PollDevice(ctx, "u1")
		if err != nil || !poll.Done {
			t.Fatalf("approved: %+v %v", poll, err)
		}
		l, err := store.GetRepoLink(ctx, h.st.Q(), "github", "u1")
		if err != nil || l.Login != "ada" {
			t.Fatalf("%+v %v", l, err)
		}
		// The flow is used up.
		if _, err := h.svc.PollDevice(ctx, "u1"); code(err) != "device_flow_expired" {
			t.Fatalf("a second poll: %v", err)
		}
	})
}

func TestDevicePollHonoursTheIntervalWithoutAskingGitHub(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		h := deviceHarness(t, st)
		start, _ := h.svc.StartDevice(ctx, "u1")
		for i := 0; i < 5; i++ {
			poll, err := h.svc.PollDevice(ctx, "u1")
			if err != nil || poll.Done || poll.Interval < 1 || poll.Interval > 5 {
				t.Fatalf("%+v %v", poll, err)
			}
		}
		if n := h.f.DevicePolls(start.UserCode); n != 0 {
			t.Fatalf("GitHub was asked %d times within the first interval", n)
		}
		h.clk.Advance(5 * time.Second)
		h.svc.PollDevice(ctx, "u1")
		h.svc.PollDevice(ctx, "u1")
		if n := h.f.DevicePolls(start.UserCode); n != 1 {
			t.Fatalf("after the interval: %d", n)
		}
	})
}

func TestDeviceSlowDownGrowsTheInterval(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		h := deviceHarness(t, st)
		h.f.DeviceSlowDownOnce = true
		h.svc.StartDevice(ctx, "u1")
		h.clk.Advance(5 * time.Second)
		poll, err := h.svc.PollDevice(ctx, "u1")
		if err != nil || poll.Done || poll.Interval != 10 {
			t.Fatalf("%+v %v", poll, err)
		}
		h.clk.Advance(6 * time.Second)
		if poll, _ = h.svc.PollDevice(ctx, "u1"); poll.Interval < 1 || poll.Interval > 4 {
			t.Fatalf("polled at 6s with a 10s interval: %+v", poll)
		}
	})
}

func TestADevicePollCompletesOnlyTheCallersOwnFlow(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		h := deviceHarness(t, st)
		start, _ := h.svc.StartDevice(ctx, "u1")
		h.f.DeviceApprove(start.UserCode, "ada")
		h.clk.Advance(6 * time.Second)
		// Another person has no flow: theirs is not found, ada's is not theirs to finish.
		if _, err := h.svc.PollDevice(ctx, "u2"); code(err) != "device_flow_expired" {
			t.Fatalf("%v", err)
		}
		if _, err := store.GetRepoLink(ctx, h.st.Q(), "github", "u2"); err == nil {
			t.Fatal("bob got a link")
		}
		if _, err := store.GetRepoLink(ctx, h.st.Q(), "github", "u1"); err == nil {
			t.Fatal("ada's flow was finished by someone's poll")
		}
		if poll, err := h.svc.PollDevice(ctx, "u1"); err != nil || !poll.Done {
			t.Fatalf("%+v %v", poll, err)
		}
	})
}

func TestADeviceFlowExpiresAndStartingAgainReplacesIt(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		h := deviceHarness(t, st)
		first, _ := h.svc.StartDevice(ctx, "u1")
		second, err := h.svc.StartDevice(ctx, "u1")
		if err != nil || second.UserCode == first.UserCode {
			t.Fatalf("%+v %v", second, err)
		}
		h.f.DeviceApprove(first.UserCode, "ada")
		h.clk.Advance(6 * time.Second)
		if poll, err := h.svc.PollDevice(ctx, "u1"); err != nil || poll.Done {
			t.Fatalf("the replaced flow finished: %+v %v", poll, err)
		}
		h.clk.Advance(16 * time.Minute)
		if _, err := h.svc.PollDevice(ctx, "u1"); code(err) != "device_flow_expired" {
			t.Fatalf("%v", err)
		}
	})
}

func TestDeviceFlowRefusals(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		h := deviceHarness(t, st)
		start, _ := h.svc.StartDevice(ctx, "u1")
		h.f.DeviceDeny(start.UserCode)
		h.clk.Advance(6 * time.Second)
		if _, err := h.svc.PollDevice(ctx, "u1"); code(err) != "provider_refused" || status(err) != http.StatusForbidden {
			t.Fatalf("denied: %v", err)
		}
		if _, err := h.svc.PollDevice(ctx, "u1"); code(err) != "device_flow_expired" {
			t.Fatalf("a denied flow stays: %v", err)
		}
		h.f.DeviceDisabled = true
		if _, err := h.svc.StartDevice(ctx, "u1"); code(err) != "provider_refused" {
			t.Fatalf("switch off: %v", err)
		}
	})
}

func TestDeviceFlowNeedsAnApp(t *testing.T) {
	storetest.Each(t, func(t *testing.T, st *store.Store) {
		h := newHarness(t, st)
		h.user("u1", "ada")
		if _, err := h.svc.StartDevice(ctx, "u1"); code(err) != "provider_not_configured" {
			t.Fatalf("%v", err)
		}
	})
}
