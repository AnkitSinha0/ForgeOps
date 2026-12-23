package handlers

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

// decodeJSON reads every API request body. Whatever arrives, it must not panic, must
// refuse anything that isn't exactly one object of the expected shape, and its error
// message must stay short: it must never echo a large part of the caller's input back.
// SECURITY_TESTING.md check 8.
func FuzzDecodeJSON(f *testing.F) {
	f.Add([]byte(`{"name":"web","repo_url":"https://github.com/a/b","branch":"main"}`), "application/json")
	f.Add([]byte(`{"tenant_id":"x"}`), "application/json")
	f.Add([]byte(`{"name":"a"}{"name":"b"}`), "application/json")
	f.Add([]byte(`{"`+string(bytes.Repeat([]byte("x"), 200))+`":1}`), "application/json")
	f.Add([]byte(`{}`), "text/plain")
	f.Add([]byte(`[`), "application/json; charset=utf-8")
	f.Fuzz(func(t *testing.T, body []byte, contentType string) {
		r := httptest.NewRequest(http.MethodPost, "/v1/projects", bytes.NewReader(body))
		r.Header.Set("Content-Type", contentType)
		var dst struct {
			Name    string `json:"name"`
			RepoURL string `json:"repo_url"`
			Branch  string `json:"branch"`
		}
		err := decodeJSON(httptest.NewRecorder(), r, &dst)
		if err == nil {
			return
		}
		var re *requestError
		if !errors.As(err, &re) {
			t.Fatalf("decodeJSON returned %T, not a requestError: %v", err, err)
		}
		// The longest message names an unknown field of at most maxEchoedField bytes.
		if len(re.Error()) > maxEchoedField+64 {
			t.Fatalf("error message is %d bytes long for a %d-byte body: %q", len(re.Error()), len(body), re.Error())
		}
	})
}
