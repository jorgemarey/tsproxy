package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tailscale/tailcat"
	"tailscale.com/types/key"
)

// testTailcatAddr returns a valid tailcat address, without any network use.
func testTailcatAddr(t *testing.T) string {
	t.Helper()
	k := tailcat.NewPrivateKey()
	k.Public.RegionID = 1
	return string(k.Public.Addr())
}

func TestCheckNetwork(t *testing.T) {
	tc := testTailcatAddr(t)
	tests := []struct {
		name    string
		tailcat bool
		set     []string
		serve   []string
		forward []string
		wantErr string
	}{
		{name: "tailnet", serve: []string{"80=127.0.0.1:8080,tls"}, forward: []string{"db:5432"}},
		{name: "tailcat", tailcat: true, set: []string{"tailcat-allow", "dir"}, serve: []string{"80=127.0.0.1:8080"}, forward: []string{"5432=" + tc + ":5432"}},
		{name: "tailnet flag with tailcat", tailcat: true, set: []string{"hostname"}, wantErr: "-hostname can't be used with -tailcat"},
		{name: "tailcat flag without tailcat", set: []string{"tailcat-addr-file"}, wantErr: "-tailcat-addr-file requires -tailcat"},
		{name: "tls with tailcat", tailcat: true, serve: []string{"443=127.0.0.1:8080,tls"}, wantErr: "isn't supported with -tailcat"},
		{name: "tailnet host with tailcat", tailcat: true, forward: []string{"db:5432"}, wantErr: "TAILCAT_ADDRESS:PORT"},
		{name: "tailcat address without tailcat", forward: []string{"5432=" + tc + ":5432"}, wantErr: "requires -tailcat"},
	}
	for _, tt := range tests {
		cfg := &serveConfig{tailcat: tt.tailcat, setFlags: map[string]bool{}}
		for _, f := range tt.set {
			cfg.setFlags[f] = true
		}
		network := "tailnet"
		if tt.tailcat {
			network = "tailcat"
		}
		mappings, err := parseMappings(tt.serve, tt.forward, network, nil)
		if err != nil {
			t.Fatalf("%s: parseMappings: %v", tt.name, err)
		}
		err = cfg.checkNetwork(mappings)
		switch {
		case tt.wantErr == "" && err != nil:
			t.Errorf("%s: unexpected error: %v", tt.name, err)
		case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
			t.Errorf("%s: error = %v, want one containing %q", tt.name, err, tt.wantErr)
		}
	}
}

// TestMappingStringRedactsTailcatAddr checks that logs don't contain whole
// tailcat addresses, which work as passwords.
func TestMappingStringRedactsTailcatAddr(t *testing.T) {
	tc := testTailcatAddr(t)
	mappings, err := parseMappings(nil, []string{"5432=" + tc + ":5432"}, "tailcat", nil)
	if err != nil {
		t.Fatal(err)
	}
	s := mappings[0].String()
	if strings.Contains(s, tc) {
		t.Fatalf("String() = %q contains the whole tailcat address", s)
	}
	if want := "127.0.0.1:5432 -> tailcat " + tc[:12] + "…:5432"; s != want {
		t.Fatalf("String() = %q, want %q", s, want)
	}
}

func TestParseNodeKeys(t *testing.T) {
	a, b := key.NewNode().Public(), key.NewNode().Public()
	got, err := parseNodeKeys(a.String() + ", " + b.String() + ",")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != a || got[1] != b {
		t.Fatalf("parseNodeKeys() = %v, want [%v %v]", got, a, b)
	}
	if _, err := parseNodeKeys("nodekey:zz"); err == nil {
		t.Fatal("parseNodeKeys accepted an invalid key")
	}
}

// TestLoadOrCreateKey checks that a key is created once, kept private, and
// loaded unchanged afterwards, so the tailcat address stays the same.
func TestLoadOrCreateKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", tailcatServerKeyFile)
	completed := 0
	complete := func(k *tailcat.PrivateKey) error {
		if k.Public.RegionID == 0 {
			completed++
			k.Public.RegionID = 7
		}
		return nil
	}

	first, err := loadOrCreateKey(path, complete)
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("key file permissions = %o, want 600", perm)
	}

	second, err := loadOrCreateKey(path, complete)
	if err != nil {
		t.Fatal(err)
	}
	if completed != 1 {
		t.Fatalf("complete filled in the key %d times, want 1", completed)
	}
	if !first.Private.Equal(second.Private) || !first.Public.PresharedKey.Equal(second.Public.PresharedKey) || second.Public.RegionID != 7 {
		t.Fatal("the loaded key differs from the created one")
	}
	if first.Public.Addr() != second.Public.Addr() {
		t.Fatal("the tailcat address changed after reloading the key")
	}
}

func TestIsTailcatAddr(t *testing.T) {
	for s, want := range map[string]bool{
		testTailcatAddr(t): true,
		"db":               false,
		"tcfoo":            false,
		"100.64.0.1":       false,
	} {
		if got := isTailcatAddr(s); got != want {
			t.Errorf("isTailcatAddr(%q) = %v, want %v", s, got, want)
		}
	}
}
