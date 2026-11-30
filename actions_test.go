package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/osshield/gopbs"
	"github.com/osshield/gopbs/archive"
	"github.com/osshield/gopbs/pbs"
	"github.com/osshield/gopbs/pbs/pbstest"
	"github.com/osshield/gopbs/pxar"
	"github.com/osshield/gopbs/restore"
)

// sourceTree writes a small tree to back up.
func sourceTree(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	for name, content := range map[string]string{
		"etc/motd":        "hello\x1b[31m red\n",
		"etc/app/conf":    "key=value\n",
		"var/blob.bin":    "\x00\x01\x02binary",
		"var/lib/db/data": strings.Repeat("x", 100_000),
	} {
		p := filepath.Join(src, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("motd", filepath.Join(src, "etc/motd.link")); err != nil {
		t.Fatal(err)
	}
	return src
}

func localArchive(t *testing.T, src string) *pxar.FS {
	t.Helper()
	a, err := archive.New(archive.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.AddDirectory(src); err != nil {
		t.Fatal(err)
	}
	stream, err := a.GenerateV1(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer stream.Close()
	data, err := io.ReadAll(stream)
	if err != nil {
		t.Fatal(err)
	}
	fsys, err := pxar.OpenV1(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		t.Fatal(err)
	}
	return fsys
}

func tarNames(t *testing.T, data []byte) map[string]string {
	t.Helper()
	out := map[string]string{}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		out[h.Name] = string(body) + h.Linkname
	}
}

func TestExportAndPreview(t *testing.T) {
	fsys := localArchive(t, sourceTree(t))
	ctx := context.Background()

	var buf bytes.Buffer
	var progressed int
	// "etc/app" lies inside "etc" and must not be written twice.
	if err := exportArchive(ctx, fsys, []string{"etc", "etc/app"}, &buf, false, func(n int) { progressed += n }); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"etc/": "", "etc/app/": "", "etc/app/conf": "key=value\n",
		"etc/motd": "hello\x1b[31m red\n", "etc/motd.link": "motd",
	}
	if got := tarNames(t, buf.Bytes()); !reflect.DeepEqual(got, want) {
		t.Fatalf("tar = %q, want %q", got, want)
	}
	if progressed != len("key=value\n")+len("hello\x1b[31m red\n") {
		t.Fatalf("progress = %d", progressed)
	}

	buf.Reset()
	if err := exportArchive(ctx, fsys, []string{"."}, &buf, true, func(int) {}); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	if !strings.Contains(strings.Join(names, ","), "var/lib/db/data") || len(names) != 10 {
		t.Fatalf("zip entries %q", names)
	}

	open := func(name string) io.Reader {
		f, err := fsys.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	text, _ := previewText(open("etc/motd"))
	if text != "hello·[31m red\n" {
		t.Fatalf("escape sequences must be neutralized: %q", text)
	}
	if text, _ := previewText(open("var/blob.bin")); !strings.HasPrefix(text, "binary file") {
		t.Fatalf("binary preview %q", text)
	}
}

// TestAgainstMockServer runs the browse → restore → export path against
// gopbs's in-process PBS mock.
func TestAgainstMockServer(t *testing.T) {
	m := pbstest.NewServer(t)
	src := sourceTree(t)
	ctx := context.Background()
	p := Profile{Name: "mock", URL: m.URL, Fingerprint: m.Fingerprint, Auth: "password", User: "user@pam"}

	// Log in like the password step does, then back up with the ticket.
	anon, err := pbs.NewClient(pbs.Config{BaseURL: p.URL, Fingerprint: p.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	login, err := anon.Login(ctx, p.User, pbstest.Password)
	if err != nil || login.TFA != nil {
		t.Fatalf("login: %+v %v", login, err)
	}
	c := &conn{p: p, auth: login.Auth, clients: map[[2]string]*pbs.Client{}}
	if _, err := gopbs.Backup(ctx, gopbs.BackupOptions{
		Client:  c.cfg("store1", ""),
		Archive: archive.Options{Name: "root"},
		Ref:     pbs.SnapshotRef{ID: "web1"},
		Paths:   []string{src},
	}); err != nil {
		t.Fatal(err)
	}

	cl, err := c.client("store1", "")
	if err != nil {
		t.Fatal(err)
	}
	groups, err := cl.ListGroups(ctx)
	if err != nil || len(groups) != 1 || groups[0].ID != "web1" {
		t.Fatalf("groups %+v %v", groups, err)
	}
	snaps, err := cl.ListSnapshots(ctx, groups[0].Type, groups[0].ID)
	if err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots %+v %v", snaps, err)
	}
	var archives []string
	for _, f := range snaps[0].Files {
		if sf, ok := classify(f); ok && sf.kind == "archive" {
			archives = append(archives, sf.archive)
		}
	}
	if !reflect.DeepEqual(archives, []string{"root"}) {
		t.Fatalf("archives %v from %v", archives, snaps[0].Files)
	}

	vctx, cancel := context.WithCancel(ctx)
	v := &snapView{c: c, ds: "store1", info: snaps[0], ctx: vctx, cancel: cancel, archives: map[string]*pxar.FS{}}
	defer v.close()
	sess, err := v.session()
	if err != nil {
		t.Fatal(err)
	}
	root, err := gopbs.Browse(vctx, sess, "root")
	if err != nil {
		t.Fatal(err)
	}
	av := &archiveView{snap: v, name: "root", root: root, marks: map[string]bool{"var/lib": true, "etc/motd": true}}
	paths := av.selection("ignored")
	if !reflect.DeepEqual(paths, []string{"etc/motd", "var/lib"}) || av.size(paths) != 100_000+uint64(len("hello\x1b[31m red\n")) {
		t.Fatalf("selection %v, size %d", paths, av.size(paths))
	}

	target := filepath.Join(t.TempDir(), "out")
	var restored int
	if _, err := gopbs.Restore(ctx, gopbs.RestoreOptions{
		Client: c.cfg("store1", ""), Ref: snaps[0].Ref, Archive: "root", Target: target, Paths: paths,
		Restore: restore.Options{OnProgress: func(_ string, n int) { restored += n }},
	}); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(target, "var/lib/db/data")); len(got) != 100_000 || uint64(restored) != av.size(paths) {
		t.Fatalf("restored %d bytes, progress %d", len(got), restored)
	}

	fsys, err := v.archive("root")
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "x.tar")
	if err := writeNew(out, func(w io.Writer) error { return exportArchive(ctx, fsys, []string{"etc/app"}, w, false, func(int) {}) }); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(out)
	if got := tarNames(t, data); got["etc/app/conf"] != "key=value\n" {
		t.Fatalf("export %q", got)
	}
	if err := writeNew(out, func(io.Writer) error { return nil }); err == nil {
		t.Fatal("writeNew must not overwrite")
	}
}
