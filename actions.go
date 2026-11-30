package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"charm.land/bubbles/v2/progress"
	tea "charm.land/bubbletea/v2"
	"github.com/osshield/gopbs"
	"github.com/osshield/gopbs/pxar"
	"github.com/osshield/gopbs/restore"
)

// opener opens content to read.
type opener func(ctx context.Context) (io.ReadCloser, error)

func restoreForm(a *app, av *archiveView, paths []string) tea.Cmd {
	v := av.snap
	what := "the whole archive"
	if len(paths) > 0 {
		what = fmt.Sprintf("%d selected path(s)", len(paths))
	}
	var total uint64
	if av.root != nil {
		total = av.size(paths)
		if paths == nil {
			total = av.size([]string{"."})
		}
	}
	def := fmt.Sprintf("./restore-%s-%s", v.info.Ref.ID, v.info.Ref.Time.Format("20060102-150405"))
	f := &formScreen{name: "restore",
		note: fmt.Sprintf("Restore %s of %s from %s.", what, av.name, v.label()),
		fields: []*field{
			newField("Target directory", def, "", false),
			optionField("Into non-empty dir", []string{"no", "yes"}, "no"),
		}}
	f.submit = func(a *app, f *formScreen) tea.Cmd {
		target := expandHome(f.fields[0].value())
		overwrite := f.fields[1].value() == "yes"
		a.popScreen(f)
		return startTask(a, "restoring "+what+" to "+target, total, func(ctx context.Context, add func(int)) (string, error) {
			res, err := gopbs.Restore(ctx, gopbs.RestoreOptions{
				Client:    v.c.cfg(v.ds, v.ns),
				MasterKey: v.c.master,
				Ref:       v.info.Ref,
				Archive:   av.name,
				Target:    target,
				Paths:     paths,
				Restore: restore.Options{
					Overwrite:  overwrite,
					OnProgress: func(_ string, n int) { add(n) },
				},
			})
			if err != nil {
				return "", err
			}
			out := "Restored to " + target
			if len(res.Warnings) > 0 {
				out += fmt.Sprintf("\n\n%d warning(s):", len(res.Warnings))
				for i, w := range res.Warnings {
					if i == 50 {
						out += "\n  …"
						break
					}
					out += "\n  " + w.Error()
				}
			}
			return out, nil
		})
	}
	return a.push(f)
}

func exportForm(a *app, v *snapView, archive string, paths []string) tea.Cmd {
	base := archive
	if len(paths) == 1 && paths[0] != "." {
		base = path.Base(paths[0])
	}
	f := &formScreen{name: "export",
		note:   fmt.Sprintf("Export %d path(s) of %s from %s.\nThe extension picks the format: .tar or .zip.", len(paths), archive, v.label()),
		fields: []*field{newField("Output file", "./"+base+".tar", "", false)}}
	f.submit = func(a *app, f *formScreen) tea.Cmd {
		target := expandHome(f.fields[0].value())
		isZip := strings.EqualFold(filepath.Ext(target), ".zip")
		a.popScreen(f)
		return startTask(a, "exporting to "+target, 0, func(ctx context.Context, add func(int)) (string, error) {
			fsys, err := v.archive(archive)
			if err != nil {
				return "", err
			}
			return "Exported to " + target, writeNew(target, func(w io.Writer) error {
				return exportArchive(ctx, fsys, paths, w, isZip, add)
			})
		})
	}
	return a.push(f)
}

func saveForm(a *app, name string, size uint64, open opener) tea.Cmd {
	f := &formScreen{name: "save", fields: []*field{newField("Save as", "./"+path.Base(name), "", false)}}
	f.submit = func(a *app, f *formScreen) tea.Cmd {
		target := expandHome(f.fields[0].value())
		a.popScreen(f)
		return startTask(a, "saving "+name, size, func(ctx context.Context, add func(int)) (string, error) {
			rc, err := open(ctx)
			if err != nil {
				return "", err
			}
			defer rc.Close()
			return "Saved to " + target, writeNew(target, func(w io.Writer) error {
				_, err := io.Copy(w, progressReader{ctx, rc, add})
				return err
			})
		})
	}
	return a.push(f)
}

func previewCmd(a *app, name string, open opener) tea.Cmd {
	return a.run("loading "+name, func() (doMsg, error) {
		ctx, cancel := timeout()
		defer cancel()
		rc, err := open(ctx)
		if err != nil {
			return nil, err
		}
		defer rc.Close()
		text, err := previewText(rc)
		if err != nil {
			return nil, err
		}
		return func(a *app) tea.Cmd { return a.push(newTextScreen(path.Base(name), text)) }, nil
	})
}

// writeNew writes a file that must not exist yet; a failed write removes it.
func writeNew(target string, write func(io.Writer) error) error {
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	err = write(f)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(target)
	}
	return err
}

func expandHome(p string) string {
	if rest, ok := strings.CutPrefix(p, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, rest)
		}
	}
	return p
}

type progressReader struct {
	ctx context.Context
	r   io.Reader
	add func(int)
}

func (p progressReader) Read(b []byte) (int, error) {
	if err := p.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := p.r.Read(b)
	p.add(n)
	return n, err
}

// exportArchive writes the given archive paths (with their subtrees) as a
// tar or zip stream. Device nodes, fifos and sockets are left out.
func exportArchive(ctx context.Context, fsys fs.ReadLinkFS, paths []string, out io.Writer, isZip bool, add func(int)) error {
	var tw *tar.Writer
	var zw *zip.Writer
	if isZip {
		zw = zip.NewWriter(out)
	} else {
		tw = tar.NewWriter(out)
	}
	for _, p := range paths {
		if coveredBy(p, paths) {
			continue
		}
		err := fs.WalkDir(fsys, p, func(name string, _ fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if name == "." {
				return nil
			}
			info, err := fsys.Lstat(name)
			if err != nil {
				return err
			}
			mode := info.Mode()
			var link string
			switch {
			case mode&fs.ModeSymlink != 0:
				if link, err = fsys.ReadLink(name); err != nil {
					return err
				}
			case !mode.IsDir() && !mode.IsRegular():
				return nil
			}

			var w io.Writer
			if zw != nil {
				h, err := zip.FileInfoHeader(info)
				if err != nil {
					return err
				}
				h.Name = name
				if mode.IsDir() {
					h.Name += "/"
				} else if mode.IsRegular() {
					h.Method = zip.Deflate
				}
				if w, err = zw.CreateHeader(h); err != nil {
					return err
				}
				if link != "" {
					_, err = io.WriteString(w, link)
					return err
				}
			} else {
				h, err := tar.FileInfoHeader(info, link)
				if err != nil {
					return err
				}
				h.Name = name
				if mode.IsDir() {
					h.Name += "/"
				}
				if n, ok := info.Sys().(*pxar.Node); ok {
					h.Uid, h.Gid = int(n.UID), int(n.GID)
				}
				if err := tw.WriteHeader(h); err != nil {
					return err
				}
				w = tw
			}
			if !mode.IsRegular() {
				return nil
			}
			f, err := fsys.Open(name)
			if err != nil {
				return err
			}
			defer f.Close()
			_, err = io.Copy(w, progressReader{ctx, f, add})
			return err
		})
		if err != nil {
			return err
		}
	}
	if zw != nil {
		return zw.Close()
	}
	return tw.Close()
}

// coveredBy reports whether another path contains p.
func coveredBy(p string, paths []string) bool {
	for _, q := range paths {
		if q != p && (q == "." || strings.HasPrefix(p, q+"/")) {
			return true
		}
	}
	return false
}

const previewLimit = 256 << 10

// previewText renders the start of a file for the terminal: text with
// control characters neutralized (the content is untrusted), or a hex dump
// for binary data.
func previewText(r io.Reader) (string, error) {
	buf, err := io.ReadAll(io.LimitReader(r, previewLimit+1))
	if err != nil {
		return "", err
	}
	more := len(buf) > previewLimit
	buf = buf[:min(len(buf), previewLimit)]
	if bytes.IndexByte(buf[:min(len(buf), 8000)], 0) >= 0 {
		return "binary file, first 4 KiB:\n\n" + hex.Dump(buf[:min(len(buf), 4096)]), nil
	}
	text := strings.Map(func(r rune) rune {
		switch {
		case r == '\n':
			return r
		case r == '\t':
			return ' '
		case unicode.IsControl(r) || r == unicode.ReplacementChar:
			return '·'
		}
		return r
	}, string(buf))
	if more {
		text += "\n\n… (preview limited to 256 KiB)"
	}
	return text, nil
}

// --- task screen ----------------------------------------------------------

type tickMsg struct{}

func tick() tea.Cmd {
	return tea.Tick(200*time.Millisecond, func(time.Time) tea.Msg { return tickMsg{} })
}

// taskScreen shows a running restore/save/export; esc cancels it.
type taskScreen struct {
	name     string
	total    uint64
	done     atomic.Int64
	started  time.Time
	cancel   context.CancelFunc
	finished bool
	result   string
	err      error
	bar      progress.Model
}

func startTask(a *app, name string, total uint64, work func(ctx context.Context, add func(int)) (string, error)) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	t := &taskScreen{name: name, total: total, started: time.Now(), cancel: cancel, bar: progress.New(progress.WithWidth(50))}
	run := func() tea.Msg {
		res, err := work(ctx, func(n int) { t.done.Add(int64(n)) })
		return doMsg(func(*app) tea.Cmd {
			t.finished, t.result, t.err = true, res, err
			return nil
		})
	}
	return tea.Batch(a.push(t), run, tick())
}

func (t *taskScreen) title() string { return "task" }
func (t *taskScreen) close()        { t.cancel() }
func (t *taskScreen) help() string {
	if t.finished {
		return "esc/enter close"
	}
	return "esc cancel"
}

func (t *taskScreen) update(a *app, msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case tickMsg:
		if !t.finished {
			return tick()
		}
	case tea.KeyPressMsg:
		switch {
		case t.finished && (msg.String() == "esc" || msg.String() == "enter" || msg.String() == "q"):
			a.pop()
		case !t.finished && msg.String() == "esc":
			t.cancel()
		}
	}
	return nil
}

func (t *taskScreen) view(*app) string {
	done := uint64(t.done.Load())
	elapsed := time.Since(t.started)
	var b strings.Builder
	b.WriteString(styleTitle.Render(t.name) + "\n\n")
	if t.total > 0 {
		b.WriteString(t.bar.ViewAs(min(float64(done)/float64(t.total), 1)) + "\n")
		b.WriteString(fmt.Sprintf("%s of %s", hsize(done), hsize(t.total)))
	} else {
		b.WriteString(hsize(done))
	}
	if s := elapsed.Seconds(); s > 0 {
		b.WriteString(fmt.Sprintf(" · %s/s · %s", hsize(uint64(float64(done)/s)), elapsed.Round(time.Second)))
	}
	b.WriteString("\n\n")
	switch {
	case t.finished && errors.Is(t.err, context.Canceled):
		b.WriteString(styleErr.Render("cancelled"))
	case t.finished && t.err != nil:
		b.WriteString(styleErr.Render("failed: " + t.err.Error()))
	case t.finished:
		b.WriteString(styleStatus.Render(t.result))
	}
	return b.String()
}
