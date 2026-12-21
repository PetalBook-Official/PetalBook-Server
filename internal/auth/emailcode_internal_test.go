package auth

import (
	"context"
	"testing"
)

// Without settings to read, signin.emailCode is off: a refusal is the safe
// answer (New always has them, so this is only a Service that was not built).
func TestTheEmailCodeSettingIsOffWhenItCannotBeRead(t *testing.T) {
	t.Parallel()
	s := &Service{}
	if s.emailCodeSetting(context.Background(), "") {
		t.Fatal("on without settings")
	}
}
