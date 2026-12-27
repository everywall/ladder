package main

import "testing"

func TestShouldLogRequests(t *testing.T) {
	tests := []struct {
		name    string
		nologs  string
		logURLs string
		want    bool
	}{
		{name: "default logs requests", want: true},
		{name: "LOG_URLS true logs requests", logURLs: "true", want: true},
		{name: "LOG_URLS false disables request logging", logURLs: "false", want: false},
		{name: "NOLOGS true disables request logging", nologs: "true", want: false},
		{name: "both disabled", nologs: "true", logURLs: "false", want: false},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("NOLOGS", tc.nologs)
			t.Setenv("LOG_URLS", tc.logURLs)
			if got := shouldLogRequests(); got != tc.want {
				t.Fatalf("shouldLogRequests() = %v, want %v", got, tc.want)
			}
		})
	}
}
