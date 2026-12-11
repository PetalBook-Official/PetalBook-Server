package githubapp_test

import (
	"errors"
	"testing"
	"time"

	"petalbook.app/server/internal/githubapp"
)

func TestDeviceFlowStartsPollsAndGivesTokens(t *testing.T) {
	f, clk, c, _ := setup(t)
	f.AddUser("ada")
	da, err := c.StartDevice(ctx, f.ClientID)
	if err != nil || da.DeviceCode == "" || da.UserCode == "" || da.VerificationURI == "" || da.Interval != 5 || da.ExpiresIn != 900 {
		t.Fatalf("%+v %v", da, err)
	}
	_, err = c.PollDevice(ctx, f.ClientID, da.DeviceCode)
	var oe *githubapp.OAuthError
	if !errors.As(err, &oe) || oe.Code != "authorization_pending" {
		t.Fatalf("waiting: %v", err)
	}
	if !f.DeviceApprove(da.UserCode, "ada") {
		t.Fatal("unknown user code")
	}
	clk.Advance(6 * time.Second)
	tok, err := c.PollDevice(ctx, f.ClientID, da.DeviceCode)
	if err != nil || tok.Access == "" {
		t.Fatalf("%+v %v", tok, err)
	}
	if u, err := c.User(ctx, tok.Access); err != nil || u.Login != "ada" {
		t.Fatalf("%+v %v", u, err)
	}
}

func TestDevicePollingTooSoonIsSlowDownWithTheNewInterval(t *testing.T) {
	f, clk, c, _ := setup(t)
	da, _ := c.StartDevice(ctx, f.ClientID)
	if _, err := c.PollDevice(ctx, f.ClientID, da.DeviceCode); err == nil {
		t.Fatal("no refusal")
	}
	clk.Advance(time.Second)
	_, err := c.PollDevice(ctx, f.ClientID, da.DeviceCode)
	var oe *githubapp.OAuthError
	if !errors.As(err, &oe) || oe.Code != "slow_down" || oe.Interval != 10 {
		t.Fatalf("%#v", err)
	}
}

func TestDeviceFlowRefusals(t *testing.T) {
	f, clk, c, _ := setup(t)
	code := func(err error) string {
		var oe *githubapp.OAuthError
		if errors.As(err, &oe) {
			return oe.Code
		}
		return "?" + err.Error()
	}
	da, _ := c.StartDevice(ctx, f.ClientID)
	f.DeviceDeny(da.UserCode)
	if _, err := c.PollDevice(ctx, f.ClientID, da.DeviceCode); code(err) != "access_denied" {
		t.Fatalf("%v", err)
	}
	da, _ = c.StartDevice(ctx, f.ClientID)
	clk.Advance(16 * time.Minute)
	if _, err := c.PollDevice(ctx, f.ClientID, da.DeviceCode); code(err) != "expired_token" {
		t.Fatalf("%v", err)
	}
	if _, err := c.PollDevice(ctx, f.ClientID, "nonsense"); code(err) != "incorrect_device_code" {
		t.Fatalf("%v", err)
	}
	f.DeviceDisabled = true
	if _, err := c.StartDevice(ctx, f.ClientID); code(err) != "device_flow_disabled" {
		t.Fatalf("%v", err)
	}
}
