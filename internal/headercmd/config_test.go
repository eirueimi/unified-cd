package headercmd

import (
	"reflect"
	"testing"
	"time"
)

func TestValidate(t *testing.T) {
	ok := []string{"gcloud", "x"}
	tests := []struct {
		name    string
		cmds    []Command
		wantErr bool
	}{
		{"proxy-authorization ok", []Command{{Header: "Proxy-Authorization", Command: ok}}, false},
		{"empty list ok", nil, false},
		{"authorization reserved", []Command{{Header: "Authorization", Command: ok}}, true},
		{"host reserved case-insensitive", []Command{{Header: "host", Command: ok}}, true},
		{"content-length reserved", []Command{{Header: "Content-Length", Command: ok}}, true},
		{"transfer-encoding reserved", []Command{{Header: "transfer-encoding", Command: ok}}, true},
		{"connection reserved", []Command{{Header: "CONNECTION", Command: ok}}, true},
		{"empty command", []Command{{Header: "X-A"}}, true},
		{"empty header", []Command{{Command: ok}}, true},
		{"duplicate", []Command{{Header: "X-A", Command: ok}, {Header: "x-a", Command: ok}}, true},
		{"invalid name", []Command{{Header: "Bad Header", Command: ok}}, true},
		{"prefix with CR", []Command{{Header: "X-A", Command: ok, Prefix: "Bearer\r\nX-Evil: 1 "}}, true},
		{"prefix with LF", []Command{{Header: "X-A", Command: ok, Prefix: "a\nb"}}, true},
		{"prefix with NUL", []Command{{Header: "X-A", Command: ok, Prefix: "a\x00b"}}, true},
		{"prefix bearer ok", []Command{{Header: "X-A", Command: ok, Prefix: "Bearer "}}, false},
		{"negative ttl", []Command{{Header: "X-A", Command: ok, TTL: -time.Second}}, true},
		{"negative timeout", []Command{{Header: "X-A", Command: ok, Timeout: -time.Second}}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := Validate(tc.cmds)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Validate() err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestValidateStaticName(t *testing.T) {
	if err := ValidateStaticName("Authorization"); err == nil {
		t.Error("Authorization should be rejected")
	}
	if err := ValidateStaticName("CF-Access-Client-Id"); err != nil {
		t.Errorf("unexpected error: %v", err)
	}
}

func TestParseStatic(t *testing.T) {
	got, err := ParseStatic([]string{
		"Proxy-Authorization: Bearer abc.def:ghi", // value keeps colons
		"X-Empty:",     // empty value ok
		"  ",           // blank skipped
		"X-No-Space:v", // no space after colon
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []Static{
		{"Proxy-Authorization", "Bearer abc.def:ghi"},
		{"X-Empty", ""},
		{"X-No-Space", "v"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if _, err := ParseStatic([]string{"no-colon"}); err == nil {
		t.Error("want error for a line without a colon")
	}
	if _, err := ParseStatic([]string{": novalue-key"}); err == nil {
		t.Error("want error for an empty name")
	}
}
