package auth

import (
	"strconv"
	"testing"
	"time"
)

// Strangers can make up as many addresses as they like: the counts they fill
// must not stop the mail to the holders of accounts, or anyone's first message.
func TestAFloodOfMadeUpAddressesDoesNotStopMail(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1_000_000, 0)}
	s := &Service{}
	s.initLimits(clk.now)
	for i := range maxLimitKeys {
		n := strconv.Itoa(i)
		s.takeMail(askedReset, "made"+n+"@up.example", "")
		s.mailSlot("to"+n+"@up.example", "")
	}
	if _, ok := s.holderSlot("holder@example.com"); !ok {
		t.Fatal("a notice to a holder is refused")
	}
	if !s.resetSlot("holder@example.com") {
		t.Fatal("a reset to a holder is refused")
	}
	for i := range 3 {
		if _, ok := s.takeMail(askedReset, "person@example.com", "ip"+strconv.Itoa(i)); !ok {
			t.Fatal("a person's request for a reset is refused")
		}
	}
	if _, ok := s.takeMail(askedReset, "person@example.com", "ip9"); ok {
		t.Fatal("the cap of an address is gone")
	}
	for i := range 5 {
		if _, ok := s.mailSlot("p"+strconv.Itoa(i)+"@example.com", "caller"); !ok {
			t.Fatal("a first message is refused")
		}
	}
	if _, ok := s.mailSlot("q@example.com", "caller"); ok {
		t.Fatal("the cap of a caller is gone")
	}
}
