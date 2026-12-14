package git

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
)

// SignatureHeader carries GitHub's HMAC-SHA256 of the raw request body. The older
// X-Hub-Signature header (HMAC-SHA1) is never read.
const SignatureHeader = "X-Hub-Signature-256"

// ErrBadSignature: the signature is missing, malformed or doesn't match.
var ErrBadSignature = errors.New("webhook signature is missing or does not match")

const signaturePrefix = "sha256="

// Sign returns the header value GitHub would send for body.
func Sign(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return signaturePrefix + hex.EncodeToString(mac.Sum(nil))
}

// VerifySignature checks header against body, byte for byte as received. The body
// must not be decoded and re-encoded first: JSON has many spellings of the same value,
// and GitHub signed exactly one of them.
//
// hmac.Equal takes the same time wherever the first differing byte is. With ==, the
// response time would reveal how many leading bytes of a guess were right, and a
// signature could be found a byte at a time.
func VerifySignature(secret, body []byte, header string) error {
	hexSig, ok := strings.CutPrefix(header, signaturePrefix)
	if !ok || len(hexSig) != sha256.Size*2 {
		return ErrBadSignature
	}
	got, err := hex.DecodeString(hexSig)
	if err != nil {
		return ErrBadSignature
	}
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	if !hmac.Equal(got, mac.Sum(nil)) {
		return ErrBadSignature
	}
	return nil
}

// PushEvent is the part of GitHub's push payload ForgeOps reads. Everything else in
// the payload, including repository.clone_url, is ignored: what to clone comes from
// the project row, never from the request.
type PushEvent struct {
	Ref     string `json:"ref"`     // refs/heads/<branch> or refs/tags/<tag>
	After   string `json:"after"`   // the commit the ref points at after the push
	Deleted bool   `json:"deleted"` // the push deleted the ref
}

const zeroSHA = "0000000000000000000000000000000000000000"

// ErrBadPayload: the body isn't a push payload ForgeOps can use.
var ErrBadPayload = errors.New("the push payload is not valid")

// ParsePush decodes a push payload. A deleted ref has an all-zero After, which is
// accepted so the caller can ignore the push; any other After must be a full SHA.
func ParsePush(body []byte) (PushEvent, error) {
	var e PushEvent
	if err := json.Unmarshal(body, &e); err != nil || e.Ref == "" {
		return PushEvent{}, ErrBadPayload
	}
	if e.After == zeroSHA {
		e.Deleted = true
	}
	if !e.Deleted && !shaPattern.MatchString(e.After) {
		return PushEvent{}, ErrBadPayload
	}
	return e, nil
}
