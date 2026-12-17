package mcpserver

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"time"
)

// confirmTTL is how long a draft can be confirmed for.
const confirmTTL = 15 * time.Minute

var (
	// errDraftExpired: the token was real once, but too long ago.
	errDraftExpired = errors.New("draft expired")
	// errDraftChanged: the token isn't for this draft, this person or this
	// session, or isn't a token at all.
	errDraftChanged = errors.New("draft changed")
)

// Sending feedback and filing a security report take two calls. The first
// returns the draft and a confirm token and writes nothing; the second sends
// the draft when it carries that token. The token covers the action, the
// person and every field of the draft, so what is sent is what was shown,
// and it can't be made up: it is keyed with the caller's bearer token, which
// the model never sees. Nothing is stored, so any replica can check it.
//
// The token proves the draft was returned first. It can't prove the person
// agreed to it: that is the assistant's rule, stated in each tool's
// description and in what the first call returns.
func confirmToken(bearer, user, action string, draft any, expires time.Time) (string, error) {
	mac, err := confirmMAC(bearer, user, action, draft, expires.Unix())
	if err != nil {
		return "", err
	}
	return strconv.FormatInt(expires.Unix(), 36) + "." + base64.RawURLEncoding.EncodeToString(mac), nil
}

// checkConfirmToken reports whether token confirms exactly this draft, for
// this person, and hasn't expired.
func checkConfirmToken(token, bearer, user, action string, draft any, now time.Time) error {
	exp, sig, ok := strings.Cut(strings.TrimSpace(token), ".")
	if !ok {
		return errDraftChanged
	}
	expires, err := strconv.ParseInt(exp, 36, 64)
	if err != nil {
		return errDraftChanged
	}
	got, err := base64.RawURLEncoding.DecodeString(sig)
	if err != nil {
		return errDraftChanged
	}
	want, err := confirmMAC(bearer, user, action, draft, expires)
	if err != nil {
		return err
	}
	if !hmac.Equal(got, want) {
		return errDraftChanged
	}
	// Checked after the signature, so only a real token is told it expired.
	if !now.Before(time.Unix(expires, 0)) {
		return errDraftExpired
	}
	return nil
}

func confirmMAC(bearer, user, action string, draft any, expires int64) ([]byte, error) {
	// encoding/json writes struct fields in a fixed order, so the same draft
	// always gives the same bytes.
	body, err := json.Marshal(draft)
	if err != nil {
		return nil, err
	}
	key := sha256.Sum256([]byte("feedback-mcp-confirm-v1\x00" + bearer))
	mac := hmac.New(sha256.New, key[:])
	for _, part := range []string{action, user, strconv.FormatInt(expires, 10)} {
		_, _ = mac.Write([]byte(part))
		_, _ = mac.Write([]byte{0})
	}
	_, _ = mac.Write(body)
	return mac.Sum(nil), nil
}
