package main

import (
	"archive/zip"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/osshield/gopbs"
	"github.com/osshield/gopbs/archive"
	"github.com/osshield/gopbs/pbs"
	"github.com/osshield/gopbs/pbs/pbstest"
	"github.com/zalando/go-keyring"
)

// harness runs the app model like the tea runtime does: commands in
// goroutines, their messages fed back through Update on one goroutine.
type harness struct {
	t    *testing.T
	a    *app
	msgs chan tea.Msg
}

func newHarness(t *testing.T, cfg *Config) *harness {
	keyring.MockInit()
	h := &harness{t: t, a: newApp(filepath.Join(t.TempDir(), "config.json"), cfg), msgs: make(chan tea.Msg, 64)}
	h.a.Update(tea.WindowSizeMsg{Width: 120, Height: 40})
	return h
}

func (h *harness) exec(c tea.Cmd) {
	if c != nil {
		go func() { h.msgs <- c() }()
	}
}

func (h *harness) handle(msg tea.Msg) {
	switch m := msg.(type) {
	case nil:
		return
	case tea.BatchMsg:
		for _, c := range m {
			h.exec(c)
		}
		return
	}
	if strings.HasPrefix(fmt.Sprintf("%T", msg), "cursor.") { // blink timers
		return
	}
	_, cmd := h.a.Update(msg)
	h.exec(cmd)
}

func (h *harness) view() string { return ansi.Strip(h.a.View().Content) }

// waitFor processes messages until the screen shows text.
func (h *harness) waitFor(text string) {
	h.t.Helper()
	deadline := time.After(10 * time.Second)
	for !strings.Contains(h.view(), text) {
		select {
		case m := <-h.msgs:
			h.handle(m)
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			h.t.Fatalf("timed out waiting for %q; screen:\n%s", text, h.view())
		}
	}
}

func (h *harness) press(keys ...string) {
	special := map[string]rune{"enter": tea.KeyEnter, "esc": tea.KeyEscape, "tab": tea.KeyTab,
		"down": tea.KeyDown, "right": tea.KeyRight, "space": tea.KeySpace}
	for _, k := range keys {
		msg := tea.KeyPressMsg{Code: rune(k[0]), Text: k}
		if r, ok := special[k]; ok {
			msg = tea.KeyPressMsg{Code: r}
		}
		h.handle(msg)
	}
}

func (h *harness) typ(s string) {
	for _, r := range s {
		h.handle(tea.KeyPressMsg{Code: r, Text: string(r)})
	}
}

// form returns the form on top, to set long default values directly.
func (h *harness) form() *formScreen {
	h.t.Helper()
	f, ok := h.a.top().(*formScreen)
	if !ok {
		h.t.Fatalf("top screen is %T", h.a.top())
	}
	return f
}

func mockWithBackup(t *testing.T) *pbstest.Server {
	m := pbstest.NewServer(t)
	_, err := gopbs.Backup(t.Context(), gopbs.BackupOptions{
		Client:  pbs.Config{BaseURL: m.URL, Auth: pbs.TokenAuth{AuthID: "a@pbs!t", Secret: "s"}, Fingerprint: m.Fingerprint, Datastore: "store1"},
		Archive: archive.Options{Name: "root"},
		Ref:     pbs.SnapshotRef{ID: "web1"},
		Paths:   []string{sourceTree(t)},
		Blobs:   []gopbs.Blob{{Name: "app-meta.json", Data: []byte(`{"app":"demo"}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// TestUIPasswordTFAFlow adds a profile, trusts the certificate, logs in
// with a second factor, browses, previews, restores and exports.
func TestUIPasswordTFAFlow(t *testing.T) {
	m := mockWithBackup(t)
	m.Lock()
	m.TFA = true
	m.Unlock()
	h := newHarness(t, &Config{})
	out := t.TempDir()

	h.waitFor("(empty)")
	h.press("a")
	h.typ("mock")
	h.press("tab")
	h.typ(m.URL)
	h.press("tab", "right") // token → password
	h.press("tab")
	h.typ("user@pam")
	h.press("enter")
	h.waitFor("password user@pam")

	h.press("enter")
	h.waitFor("not trusted by the system")
	h.press("y")
	h.waitFor("Remember in keyring")
	h.typ(pbstest.Password)
	h.press("enter")
	h.waitFor("requires a second factor")
	h.typ(pbstest.TOTPCode)
	h.press("enter")
	h.waitFor("store1")
	if fp := h.a.cfg.Profiles[0].Fingerprint; !strings.EqualFold(strings.ReplaceAll(fp, ":", ""), m.Fingerprint) {
		t.Fatalf("saved fingerprint %q, server %q", fp, m.Fingerprint)
	}

	h.press("enter")
	h.waitFor("host/web1")
	h.press("enter")
	h.waitFor("KiB")
	h.press("enter")
	h.waitFor("root.pxar.didx")

	h.press("v") // app-meta.json.blob
	h.waitFor(`{"app":"demo"}`)
	h.press("esc", "down", "enter")
	h.waitFor("root:/")
	h.press("enter") // etc/
	h.waitFor("motd.link")
	h.press("down", "v") // past app/ to motd
	h.waitFor("hello·[31m red")
	h.press("esc", "space", "esc", "down", "space") // mark etc/motd and var/
	h.waitFor("2 marked")

	h.press("r")
	h.waitFor("Restore 2 selected path(s)")
	h.form().fields[0].input.SetValue(filepath.Join(out, "restored"))
	h.press("enter")
	h.waitFor("Restored to")
	for _, f := range []string{"etc/motd", "var/lib/db/data", "var/blob.bin"} {
		if _, err := os.Stat(filepath.Join(out, "restored", f)); err != nil {
			t.Error(err)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "restored", "etc/app")); err == nil {
		t.Error("unmarked etc/app was restored")
	}

	h.press("esc", "e")
	h.waitFor("Export 2 path(s)")
	h.form().fields[0].input.SetValue(filepath.Join(out, "x.zip"))
	h.press("enter")
	h.waitFor("Exported to")
	zr, err := zip.OpenReader(filepath.Join(out, "x.zip"))
	if err != nil {
		t.Fatal(err)
	}
	defer zr.Close()
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	if got := strings.Join(names, ","); got != "etc/motd,var/,var/blob.bin,var/lib/,var/lib/db/,var/lib/db/data" {
		t.Fatalf("zip entries %s", got)
	}
}

// TestUIOpenIDPaste logs in through OpenID by pasting the redirected URL.
func TestUIOpenIDPaste(t *testing.T) {
	m := mockWithBackup(t)
	h := newHarness(t, &Config{Profiles: []Profile{{Name: "sso", URL: m.URL, Fingerprint: m.Fingerprint,
		Auth: "oidc", Realm: "sso", OIDCRedirect: "http://127.0.0.1:0/"}}})
	h.a.Update(tea.WindowSizeMsg{Width: 40, Height: 40})
	h.press("enter")
	h.waitFor("https://idp.example/auth?")
	for _, line := range strings.Split(h.view(), "\n") {
		if strings.Contains(line, "idp.example") && ansi.StringWidth(line) > 40 {
			t.Fatalf("auth URL not wrapped: %q", line)
		}
	}
	h.typ("http://127.0.0.1:0/?state=" + pbstest.OIDCState + "&code=" + pbstest.OIDCCode)
	h.press("enter")
	h.waitFor("store1")
	if a, ok := h.a.conn.auth.(pbs.TicketAuth); !ok || a.Username != "alice@sso" {
		t.Fatalf("auth %+v", h.a.conn.auth)
	}
}

// TestUIConfiguredNamespace starts in the profile's datastore and namespace
// without listing datastores, and lists only namespaces below it.
func TestUIConfiguredNamespace(t *testing.T) {
	m := pbstest.NewServer(t)
	for _, ns := range []string{"tenant/a", "tenant/b/deep", "other"} {
		_, err := gopbs.Backup(t.Context(), gopbs.BackupOptions{
			Client:  pbs.Config{BaseURL: m.URL, Auth: pbs.TokenAuth{AuthID: "a@pbs!t", Secret: "s"}, Fingerprint: m.Fingerprint, Datastore: "store1", Namespace: ns},
			Archive: archive.Options{Name: "root"},
			Ref:     pbs.SnapshotRef{ID: "in-" + strings.ReplaceAll(ns, "/", "-")},
			Paths:   []string{sourceTree(t)},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	h := newHarness(t, &Config{Profiles: []Profile{{Name: "limited", URL: m.URL, Fingerprint: m.Fingerprint,
		Auth: "token", User: "tenant@pbs!ro", Datastore: "store1", Namespace: "tenant"}}})
	if err := secretSet("limited", secretLogin, "s3cret"); err != nil {
		t.Fatal(err)
	}
	h.press("enter")
	h.waitFor("b/")
	screen := h.view()
	if !strings.Contains(screen, "a/") || strings.Contains(screen, "other") || strings.Contains(screen, "datastores") {
		t.Fatalf("screen:\n%s", screen)
	}
	h.press("down", "enter") // b/
	h.waitFor("deep/")

	m.Lock()
	defer m.Unlock()
	for _, r := range m.APIReqs {
		if r.URL.Path == "/api2/json/admin/datastore" {
			t.Fatal("datastores were listed although the profile sets one")
		}
	}
}
