package auth

import (
	"context"
	"sync/atomic"

	"petalbook.app/server/internal/mail"
	"petalbook.app/server/internal/settings"
)

// OnEmergencyLost sets what runs, in the call that judges whether an emergency account that stopped being ready
// left its organisations without one, before it looks: tests hold two such calls until both are there, so that
// each sees the other's change.
func OnEmergencyLost(s *Service, f func(user string)) { s.emergencyLostHook.Store(&f) }

// OnSetupOpen sets what runs in Setup after it has found setup open and before it judges the token: tests hold
// one setup there while another one finishes.
func OnSetupOpen(s *Service, f func()) { s.setupOpenHook.Store(&f) }

// IPFailures is how many failures are counted against an address in the current window.
func IPFailures(ctx context.Context, s *Service, ip string) int {
	return s.failIP.Count("ip:"+ip, s.sec(ctx).window)
}

// HashOps reports how many password hashes the service has started. Tests use
// it to check that a sign-in for an unknown user costs what any other does.
func HashOps(s *Service) int64 { return s.hasher.ops.Load() }

// HashPeak reports the most password hashes that ever ran at the same time.
func HashPeak(s *Service) int64 { return s.hasher.peak.Load() }

// CaptchaSolution reads the answer of an image challenge, without using it up
// (tests cannot read the picture).
func CaptchaSolution(s *Service, id string) string { return s.capStore.Get(id, false) }

// CaptchaHeld is how many image challenges are held in memory.
func CaptchaHeld(s *Service) int { return s.capStore.Len() }

// SettingsComputes counts the times the layered settings are read from the
// database (not from their cache) from now on.
func SettingsComputes(s *Service) *atomic.Int64 { return settings.ComputeCounter(s.settings.Load()) }

// QueueMail queues a rendered message of a kind for a tenant as the flows do (counted, kept in the
// database when its kind is durable and its text is fit to be).
func QueueMail(s *Service, tenant, kind string, m mail.Message) error {
	return s.enqueueAs(tenant, tenant, kind, m)
}

// FailMail makes the messages of the kinds f refuses fail as the queue would refuse them (f returns
// mail.ErrQueueFull, say), before they are queued; nil ends it.
func FailMail(s *Service, f func(kind string) error) {
	if f == nil {
		s.mailFault.Store(nil)
		return
	}
	s.mailFault.Store(&f)
}
