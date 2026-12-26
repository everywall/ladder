package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestParseFlareSolverrMaxTimeout(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want int
	}{
		{name: "empty uses default", raw: "", want: 60000},
		{name: "valid positive ms", raw: "120000", want: 120000},
		{name: "zero falls back", raw: "0", want: 60000},
		{name: "negative falls back", raw: "-5000", want: 60000},
		{name: "invalid falls back", raw: "not-a-number", want: 60000},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseFlareSolverrMaxTimeout(tc.raw); got != tc.want {
				t.Fatalf("parseFlareSolverrMaxTimeout(%q) = %d, want %d", tc.raw, got, tc.want)
			}
		})
	}
}

func TestFlareSolverrRequestsUseConfiguredMaxTimeout(t *testing.T) {
	var gotTimeouts []int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req FlareSolverrRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotTimeouts = append(gotTimeouts, req.MaxTimeout)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok",
			"solution": map[string]any{
				"status":   200,
				"response": "<html>ok</html>",
				"cookies": []map[string]any{
					{"name": "cf_clearance", "value": "abc"},
				},
			},
		})
	}))
	defer srv.Close()

	oldHost := flareSolverrHost
	oldTimeout := flareSolverrMaxTimeout
	defer func() {
		flareSolverrHost = oldHost
		flareSolverrMaxTimeout = oldTimeout
	}()

	flareSolverrHost = srv.URL
	flareSolverrMaxTimeout = 120000

	page, status, err := getFlareSolverrPage("https://example.com")
	if err != nil {
		t.Fatalf("getFlareSolverrPage error: %v", err)
	}
	if status != 200 || page != "<html>ok</html>" {
		t.Fatalf("unexpected page response: status=%d page=%q", status, page)
	}

	cookies, err := getFlareSolverrCookies("https://example.com")
	if err != nil {
		t.Fatalf("getFlareSolverrCookies error: %v", err)
	}
	if cookies != "cf_clearance=abc" {
		t.Fatalf("unexpected cookies: %q", cookies)
	}

	if len(gotTimeouts) != 2 || gotTimeouts[0] != 120000 || gotTimeouts[1] != 120000 {
		t.Fatalf("got maxTimeouts %v, want [120000 120000]", gotTimeouts)
	}
}
