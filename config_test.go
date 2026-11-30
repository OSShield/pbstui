package main

import (
	"path/filepath"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// TestVault: the keyring-less file store round-trips and rejects a wrong
// password.
func TestVault(t *testing.T) {
	old, oldOK := vaultPath, keyringOK
	vaultPath, keyringOK = filepath.Join(t.TempDir(), ".pbstui.db"), func() bool { return false }
	t.Cleanup(func() { vaultPath, keyringOK, vaultPass = old, oldOK, "" })

	if err := secretSet("p", secretLogin, "x"); err != errVaultLocked {
		t.Fatalf("locked set: %v", err)
	}
	if err := vaultUnlock("pw"); err != nil {
		t.Fatal(err)
	}
	if err := secretSet("p", secretLogin, "s3cret"); err != nil {
		t.Fatal(err)
	}
	vaultPass = ""
	if vaultUnlock("wrong") == nil {
		t.Fatal("wrong password accepted")
	}
	if err := vaultUnlock("pw"); err != nil {
		t.Fatal(err)
	}
	if v, err := secretGet("p", secretLogin); err != nil || v != "s3cret" {
		t.Fatalf("get: %q %v", v, err)
	}
	secretDelete("p", secretLogin)
	if _, err := secretGet("p", secretLogin); err == nil {
		t.Fatal("deleted secret still there")
	}
}

// TestListSearch: / jumps to matches, ↑/↓ cycle them, esc leaves search.
func TestListSearch(t *testing.T) {
	s := &listScreen{onKey: func(*app, item, bool, string) tea.Cmd { return nil }}
	for _, l := range []string{"etc/", "home/", "Etcetera", "var/"} {
		s.items = append(s.items, item{label: l})
	}
	a := &app{stack: []screen{s}, h: 20}
	key := func(k string) {
		msg := tea.KeyPressMsg{Code: rune(k[0]), Text: k}
		switch k {
		case "down":
			msg = tea.KeyPressMsg{Code: tea.KeyDown}
		case "esc":
			msg = tea.KeyPressMsg{Code: tea.KeyEscape}
		}
		s.update(a, msg)
	}
	key("/")
	key("v")
	if s.cur != 3 {
		t.Fatalf("cur %d, want 3", s.cur)
	}
	key("esc")
	key("/")
	key("E")
	key("t")
	if s.cur != 0 {
		t.Fatalf("cur %d, want 0", s.cur)
	}
	key("down")
	if s.cur != 2 || !s.searching {
		t.Fatalf("cur %d searching %v, want 2 true", s.cur, s.searching)
	}
	key("esc")
	if s.searching || len(a.stack) != 1 {
		t.Fatal("esc should only end the search")
	}
}
