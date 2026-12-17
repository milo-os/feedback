package mcpserver

import (
	"errors"
	"testing"
	"time"
)

func TestAConfirmTokenIsOnlyGoodForWhatItWasMadeFor(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	draft := submitDraft{Kind: "idea", Title: "T", Body: "B"}
	token, err := confirmToken("bearer", "alice", "submit", draft, now.Add(confirmTTL))
	if err != nil {
		t.Fatal(err)
	}
	check := func(bearer, user, action string, d any, at time.Time) error {
		return checkConfirmToken(token, bearer, user, action, d, at)
	}
	if err := check("bearer", "alice", "submit", draft, now.Add(confirmTTL-time.Second)); err != nil {
		t.Errorf("the token it was made for: %v", err)
	}
	if err := check("bearer", "alice", "submit", draft, now.Add(confirmTTL)); !errors.Is(err, errDraftExpired) {
		t.Errorf("at its expiry: %v", err)
	}
	for name, err := range map[string]error{
		"another session": check("other", "alice", "submit", draft, now),
		"another person":  check("bearer", "bob", "submit", draft, now),
		"another action":  check("bearer", "alice", "security_report", draft, now),
		"another title":   check("bearer", "alice", "submit", submitDraft{Kind: "idea", Title: "T2", Body: "B"}, now),
		"another body":    check("bearer", "alice", "submit", submitDraft{Kind: "idea", Title: "T", Body: "B2"}, now),
		"another kind":    check("bearer", "alice", "submit", submitDraft{Kind: "bug", Title: "T", Body: "B"}, now),
	} {
		if !errors.Is(err, errDraftChanged) {
			t.Errorf("%s: got %v, want errDraftChanged", name, err)
		}
	}
	for _, bad := range []string{"", "x", ".", "zz.", ".AAAA", "12.!!", token + "A"} {
		if err := checkConfirmToken(bad, "bearer", "alice", "submit", draft, now); !errors.Is(err, errDraftChanged) {
			t.Errorf("%q: got %v, want errDraftChanged", bad, err)
		}
	}
	// A forged token never learns whether it would have expired.
	if err := checkConfirmToken("1.AAAA", "bearer", "alice", "submit", draft, now); !errors.Is(err, errDraftChanged) {
		t.Errorf("an old forged token: %v", err)
	}
}
