package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"path"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/osshield/gopbs"
	"github.com/osshield/gopbs/catalog"
	"github.com/osshield/gopbs/pbs"
	"github.com/osshield/gopbs/pxar"
)

func isEnter(k string) bool { return k == "enter" || k == "right" || k == "l" }

func datastoresScreen(stores []pbs.Datastore) screen {
	s := &listScreen{name: "datastores", keys: "enter open"}
	for _, d := range stores {
		s.items = append(s.items, item{label: d.Name, detail: d.Comment, data: d.Name})
	}
	s.onKey = func(a *app, it item, ok bool, key string) tea.Cmd {
		if ok && isEnter(key) {
			return nsScreen(a, it.data.(string), "")
		}
		return nil
	}
	return s
}

// nsScreen lists a namespace: its child namespaces, then its groups.
func nsScreen(a *app, ds, ns string) tea.Cmd {
	name := ds
	if ns != "" {
		name = path.Base(ns)
	}
	s := &listScreen{name: name, keys: "enter open"}
	s.loading = true
	s.onKey = func(a *app, it item, ok bool, key string) tea.Cmd {
		if !ok || !isEnter(key) {
			return nil
		}
		switch d := it.data.(type) {
		case pbs.Namespace:
			return nsScreen(a, ds, d.Path)
		case pbs.Group:
			return snapshotsScreen(a, ds, ns, d)
		}
		return nil
	}
	c := a.conn
	load := a.run("loading "+name, func() (doMsg, error) {
		cl, err := c.client(ds, ns)
		if err != nil {
			return nil, err
		}
		ctx, cancel := timeout()
		defer cancel()
		// No namespaces on servers before 2.2, nor for credentials that may
		// only read groups here.
		nss, err := cl.ListNamespaces(ctx)
		if err != nil && !errors.Is(err, pbs.ErrNotFound) && !errors.Is(err, pbs.ErrAuth) {
			return nil, err
		}
		groups, err := cl.ListGroups(ctx)
		if err != nil {
			return nil, err
		}
		return func(a *app) tea.Cmd {
			s.loading = false
			for _, n := range nss {
				s.items = append(s.items, item{label: path.Base(n.Path) + "/", detail: strings.TrimSpace("namespace " + n.Comment), data: n})
			}
			for _, g := range groups {
				s.items = append(s.items, item{label: g.Type + "/" + g.ID, data: g,
					detail: joinNonEmpty(fmt.Sprintf("%d snapshots", g.Count), "last "+fmtTime(g.LastBackup), g.Owner, g.Comment)})
			}
			return nil
		}, nil
	})
	return tea.Batch(a.push(s), load)
}

func snapshotsScreen(a *app, ds, ns string, g pbs.Group) tea.Cmd {
	s := &listScreen{name: g.Type + "/" + g.ID, keys: "enter open"}
	s.loading = true
	s.onKey = func(a *app, it item, ok bool, key string) tea.Cmd {
		if ok && isEnter(key) {
			return filesScreen(a, ds, ns, it.data.(pbs.SnapshotInfo))
		}
		return nil
	}
	c := a.conn
	load := a.run("loading snapshots", func() (doMsg, error) {
		cl, err := c.client(ds, ns)
		if err != nil {
			return nil, err
		}
		ctx, cancel := timeout()
		defer cancel()
		snaps, err := cl.ListSnapshots(ctx, g.Type, g.ID)
		if err != nil {
			return nil, err
		}
		return func(a *app) tea.Cmd {
			s.loading = false
			for _, sn := range snaps {
				var flags []string
				if sn.Encrypted {
					flags = append(flags, "encrypted")
				}
				if sn.Protected {
					flags = append(flags, "protected")
				}
				s.items = append(s.items, item{label: fmtTime(sn.Ref.Time), data: sn,
					detail: joinNonEmpty(hsize(sn.Size), strings.Join(flags, ","), sn.Comment)})
			}
			return nil
		}, nil
	})
	return tea.Batch(a.push(s), load)
}

// snapView is an open snapshot: a reader session and its opened archives,
// shared by the screens below it and closed with the files screen.
type snapView struct {
	c      *conn
	ds, ns string
	info   pbs.SnapshotInfo
	ctx    context.Context // bounds the session and every archive read
	cancel context.CancelFunc

	mu       sync.Mutex
	sess     *pbs.ReaderSession
	archives map[string]*pxar.FS
}

func (v *snapView) session() (*pbs.ReaderSession, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.sess == nil {
		sess, err := gopbs.OpenSnapshot(v.ctx, v.c.cfg(v.ds, v.ns), v.info.Ref, v.c.master)
		if err != nil {
			return nil, err
		}
		v.sess = sess
	}
	return v.sess, nil
}

func (v *snapView) archive(name string) (*pxar.FS, error) {
	sess, err := v.session()
	if err != nil {
		return nil, err
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if f := v.archives[name]; f != nil {
		return f, nil
	}
	f, err := gopbs.OpenArchive(v.ctx, sess, name)
	if err != nil {
		return nil, err
	}
	v.archives[name] = f
	return f, nil
}

func (v *snapView) close() {
	v.cancel()
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.sess != nil {
		v.sess.Close()
	}
}

func (v *snapView) label() string {
	return fmt.Sprintf("%s/%s/%s", v.info.Ref.Type, v.info.Ref.ID, fmtTime(v.info.Ref.Time))
}

type snapFile struct {
	file, archive, kind string // kind: archive, blob, stream, image
}

func classify(file string) (snapFile, bool) {
	switch {
	case file == "index.json.blob", file == "catalog.pcat1.didx", strings.HasSuffix(file, ".ppxar.didx"):
		return snapFile{}, false // manifest, catalog, v2 payload: implied
	case strings.HasSuffix(file, ".pxar.didx"):
		return snapFile{file, strings.TrimSuffix(file, ".pxar.didx"), "archive"}, true
	case strings.HasSuffix(file, ".mpxar.didx"):
		return snapFile{file, strings.TrimSuffix(file, ".mpxar.didx"), "archive"}, true
	case strings.HasSuffix(file, ".blob"):
		return snapFile{file, "", "blob"}, true
	case strings.HasSuffix(file, ".fidx"):
		return snapFile{file, "", "image"}, true
	}
	return snapFile{file, "", "stream"}, true
}

func filesScreen(a *app, ds, ns string, info pbs.SnapshotInfo) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	v := &snapView{c: a.conn, ds: ds, ns: ns, info: info, ctx: ctx, cancel: cancel, archives: map[string]*pxar.FS{}}
	s := &listScreen{name: fmtTime(info.Ref.Time), onClose: v.close,
		keys: "enter open · v view · s save · r restore archive · e export archive"}
	for _, f := range info.Files {
		sf, ok := classify(f)
		if !ok {
			continue
		}
		detail := map[string]string{
			"archive": "file archive", "blob": "blob", "stream": "data stream",
			"image": "VM disk image",
		}[sf.kind]
		s.items = append(s.items, item{label: f, detail: detail, data: sf})
	}
	if info.Encrypted && a.conn.crypt == nil && a.conn.master == nil {
		a.fail(errors.New("this snapshot is encrypted: set a key file or master key in the profile"))
	}
	s.onKey = func(a *app, it item, ok bool, key string) tea.Cmd {
		if !ok {
			return nil
		}
		sf := it.data.(snapFile)
		open := func(ctx context.Context) (io.ReadCloser, error) {
			sess, err := v.session()
			if err != nil {
				return nil, err
			}
			if sf.kind == "blob" {
				data, err := sess.DownloadBlob(ctx, sf.file)
				return io.NopCloser(bytes.NewReader(data)), err
			}
			return sess.OpenDynamicIndex(ctx, sf.file) // streams .fidx images too
		}
		switch {
		case sf.kind == "archive" && isEnter(key):
			return openArchive(a, v, sf.archive)
		case sf.kind == "image" && isEnter(key):
			return openImage(a, v, sf.file)
		case sf.kind == "archive" && key == "r":
			return restoreForm(a, &archiveView{snap: v, name: sf.archive}, nil)
		case sf.kind == "archive" && key == "e":
			return exportForm(a, v, sf.archive, []string{"."})
		case sf.kind != "archive" && (isEnter(key) || key == "v"):
			return previewCmd(a, sf.file, open)
		case sf.kind != "archive" && key == "s":
			return saveForm(a, sf.file, 0, open)
		}
		return nil
	}
	return a.push(s)
}

// archiveView is one archive's tree, shared by its directory screens.
type archiveView struct {
	snap  *snapView
	name  string
	root  *catalog.Entry // nil until browsed
	marks map[string]bool
}

func (av *archiveView) lookup(p string) *catalog.Entry {
	e := av.root
	if p == "." || p == "" {
		return e
	}
	for _, part := range strings.Split(p, "/") {
		if e == nil {
			return nil
		}
		e = e.Child(part)
	}
	return e
}

// size sums the file sizes below the given paths.
func (av *archiveView) size(paths []string) uint64 {
	var walk func(e *catalog.Entry) uint64
	walk = func(e *catalog.Entry) uint64 {
		n := e.Size
		for _, c := range e.Children {
			n += walk(c)
		}
		return n
	}
	var total uint64
	for _, p := range paths {
		if e := av.lookup(p); e != nil {
			total += walk(e)
		}
	}
	return total
}

func openArchive(a *app, v *snapView, name string) tea.Cmd {
	return a.run("reading catalog of "+name, func() (doMsg, error) {
		sess, err := v.session()
		if err != nil {
			return nil, err
		}
		root, err := gopbs.Browse(v.ctx, sess, name)
		if err != nil {
			return nil, err
		}
		av := &archiveView{snap: v, name: name, root: root, marks: map[string]bool{}}
		return func(a *app) tea.Cmd { return a.push(treeScreen(av, "")) }, nil
	})
}

type treeEntry struct {
	path string
	e    *catalog.Entry
}

func treeScreen(av *archiveView, dir string) *listScreen {
	name := path.Base(dir)
	if dir == "" {
		name = av.name + ":/"
	}
	s := &listScreen{name: name,
		keys: "enter open · space mark · v view · s save · r restore · R restore all · e export"}
	children := slices.Clone(av.lookup(dir).Children)
	sort.SliceStable(children, func(i, j int) bool {
		di, dj := children[i].Type == catalog.TypeDirectory, children[j].Type == catalog.TypeDirectory
		if di != dj {
			return di
		}
		return children[i].Name < children[j].Name
	})
	for _, c := range children {
		p := path.Join(dir, c.Name)
		label, detail := c.Name, ""
		switch c.Type {
		case catalog.TypeDirectory:
			label += "/"
		case catalog.TypeFile:
			detail = hsize(c.Size) + " · " + fmtTime(time.Unix(c.MtimeSecs, 0))
		case catalog.TypeSymlink:
			detail = "symlink"
		case catalog.TypeHardlink:
			detail = "hardlink"
		default:
			detail = "special file"
		}
		s.items = append(s.items, item{label: label, detail: detail, data: treeEntry{p, c}})
	}
	s.mark = func(it item) bool { return av.marks[it.data.(treeEntry).path] }
	s.header = func() string {
		h := styleDim.Render(av.snap.label() + "  " + av.name + ":/" + dir)
		if n := len(av.marks); n > 0 {
			h += styleMark.Render(fmt.Sprintf("  %d marked (%s)", n, hsize(av.size(av.selection("")))))
		}
		return h
	}
	s.onKey = func(a *app, it item, ok bool, key string) tea.Cmd {
		if key == "R" {
			return restoreForm(a, av, nil)
		}
		if !ok {
			return nil
		}
		te := it.data.(treeEntry)
		file := func(context.Context) (io.ReadCloser, error) {
			fsys, err := av.snap.archive(av.name)
			if err != nil {
				return nil, err
			}
			return fsys.Open(te.path)
		}
		switch {
		case key == "space":
			if av.marks[te.path] {
				delete(av.marks, te.path)
			} else {
				av.marks[te.path] = true
			}
			s.cur = min(s.cur+1, len(s.items)-1)
		case isEnter(key) && te.e.Type == catalog.TypeDirectory:
			return a.push(treeScreen(av, te.path))
		case (isEnter(key) || key == "v") && te.e.Type == catalog.TypeFile:
			return previewCmd(a, te.path, file)
		case key == "s" && te.e.Type == catalog.TypeFile:
			return saveForm(a, te.path, te.e.Size, file)
		case key == "r":
			return restoreForm(a, av, av.selection(te.path))
		case key == "e":
			return exportForm(a, av.snap, av.name, av.selection(te.path))
		}
		return nil
	}
	return s
}

// selection returns the marked paths, or cur when nothing is marked.
func (av *archiveView) selection(cur string) []string {
	if len(av.marks) == 0 {
		if cur == "" {
			return nil
		}
		return []string{cur}
	}
	var out []string
	for p := range av.marks {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func fmtTime(t time.Time) string {
	if t.IsZero() || t.Unix() == 0 {
		return "-"
	}
	return t.Local().Format("2006-01-02 15:04:05")
}

func hsize(n uint64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := uint64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func joinNonEmpty(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " · ")
}
