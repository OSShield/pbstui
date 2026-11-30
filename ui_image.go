package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/diskfs/go-diskfs"
	"github.com/diskfs/go-diskfs/backend"
	"github.com/diskfs/go-diskfs/disk"
)

// raFile adapts a random-access image (a pbs.IndexFile, or a plain file in
// tests) to go-diskfs's read-only backing store.
type raFile struct {
	r    io.ReaderAt
	size int64
	off  int64 // ponytail: one shared Seek/Read cursor; the UI runs one job on a disk at a time
}

func (f *raFile) ReadAt(p []byte, off int64) (int, error) { return f.r.ReadAt(p, off) }
func (f *raFile) Read(p []byte) (int, error) {
	n, err := f.r.ReadAt(p, f.off)
	f.off += int64(n)
	return n, err
}
func (f *raFile) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
		f.off = off
	case io.SeekCurrent:
		f.off += off
	case io.SeekEnd:
		f.off = f.size + off
	}
	return f.off, nil
}
func (f *raFile) Stat() (fs.FileInfo, error)              { return imgInfo{f.size}, nil }
func (f *raFile) Close() error                            { return nil }
func (f *raFile) Sys() (*os.File, error)                  { return nil, backend.ErrNotSuitable }
func (f *raFile) Writable() (backend.WritableFile, error) { return nil, backend.ErrIncorrectOpenMode }
func (f *raFile) Path() string                            { return "" }

type imgInfo struct{ size int64 }

func (i imgInfo) Name() string       { return "image" }
func (i imgInfo) Size() int64        { return i.size }
func (i imgInfo) Mode() fs.FileMode  { return 0o444 }
func (i imgInfo) ModTime() time.Time { return time.Time{} }
func (i imgInfo) IsDir() bool        { return false }
func (i imgInfo) Sys() any           { return nil }

// openDisk reads the partition table of an image.
func openDisk(r io.ReaderAt, size int64) (*disk.Disk, error) {
	return diskfs.OpenBackend(&raFile{r: r, size: size})
}

func openImage(a *app, v *snapView, name string) tea.Cmd {
	return a.run("reading partition table of "+name, func() (doMsg, error) {
		sess, err := v.session()
		if err != nil {
			return nil, err
		}
		idx, err := sess.OpenDynamicIndexAt(v.ctx, name)
		if err != nil {
			return nil, err
		}
		d, err := openDisk(idx, idx.Size())
		if err != nil {
			return nil, err
		}
		return func(a *app) tea.Cmd { return a.push(partitionsScreen(v.label(), name, d)) }, nil
	})
}

// partitionsScreen lists the partitions of a disk image; a disk without a
// partition table is offered whole.
func partitionsScreen(snap, name string, d *disk.Disk) *listScreen {
	s := &listScreen{name: name, keys: "enter open"}
	s.header = func() string { return styleDim.Render(snap + "  " + name) }
	if d.Table != nil {
		for _, p := range d.Table.GetPartitions() {
			if p.GetSize() == 0 {
				continue
			}
			s.items = append(s.items, item{label: fmt.Sprintf("partition %d", p.GetIndex()), data: p.GetIndex(),
				detail: joinNonEmpty(hsize(uint64(p.GetSize())), p.Label())})
		}
	}
	// A bare filesystem's boot sector can pass for an empty MBR.
	if len(s.items) == 0 {
		s.items = append(s.items, item{label: "whole disk", detail: hsize(uint64(d.Size)) + " · no partition table", data: 0})
	}
	s.onKey = func(a *app, it item, ok bool, key string) tea.Cmd {
		if !ok || !isEnter(key) {
			return nil
		}
		i := it.data.(int)
		return a.run(fmt.Sprintf("reading filesystem of %s", it.label), func() (doMsg, error) {
			fsys, err := guestFS(d, i)
			if err != nil {
				return nil, err
			}
			label := fmt.Sprintf("%s  %s %s", snap, name, it.label)
			return func(a *app) tea.Cmd { return a.push(fsScreen(label, fsys, ".")) }, nil
		})
	}
	return s
}

// guestFS opens the filesystem of partition i (0: the whole disk): what
// go-diskfs knows, then NTFS.
func guestFS(d *disk.Disk, i int) (fs.ReadDirFS, error) {
	start, size := int64(0), d.Size
	if i > 0 {
		p, err := d.GetPartition(i)
		if err != nil {
			return nil, err
		}
		start, size = p.GetStart(), p.GetSize()
	}
	// A snapshot of a running system has an ext4 journal to replay first.
	if j, err := ext4Journal(d.Backend, start); err != nil {
		return nil, err
	} else if j != nil {
		if d, err = openDisk(j, d.Size); err != nil {
			return nil, err
		}
	}
	fsys, err := d.GetFilesystem(i)
	var unknown *disk.UnknownFilesystemError
	if !errors.As(err, &unknown) {
		return fsys, err
	}
	n, err := openNTFS(d.Backend, start, size)
	if err != nil {
		return nil, fmt.Errorf("unsupported filesystem (ext4, FAT and NTFS can be browsed; LVM, XFS and btrfs cannot); not NTFS: %v", err)
	}
	return n, nil
}

type fsEntry struct {
	path string
	e    fs.DirEntry
}

// fsScreen lists one directory of a guest filesystem; dir is an fs.FS path
// ("." at the root).
func fsScreen(label string, fsys fs.ReadDirFS, dir string) *listScreen {
	s := &listScreen{name: path.Base(dir), keys: "enter open (dir, .vhdx as disk) · v view · s save"}
	s.header = func() string { return styleDim.Render(label + ":/" + strings.TrimPrefix(dir, ".")) }
	entries, err := fsys.ReadDir(dir)
	if err != nil {
		s.items = append(s.items, item{label: "cannot read directory", detail: err.Error()})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].IsDir() != entries[j].IsDir() {
			return entries[i].IsDir()
		}
		return entries[i].Name() < entries[j].Name()
	})
	for _, e := range entries {
		label, detail := e.Name(), ""
		switch {
		case e.IsDir():
			label += "/"
		case e.Type()&fs.ModeSymlink != 0:
			detail = "symlink"
		case e.Type().IsRegular():
			if info, err := e.Info(); err == nil {
				detail = hsize(uint64(info.Size())) + " · " + fmtTime(info.ModTime())
			}
		default:
			detail = "special file"
		}
		s.items = append(s.items, item{label: label, detail: detail, data: fsEntry{path.Join(dir, e.Name()), e}})
	}
	s.onKey = func(a *app, it item, ok bool, key string) tea.Cmd {
		fe, isEntry := it.data.(fsEntry)
		if !ok || !isEntry {
			return nil
		}
		open := func(context.Context) (io.ReadCloser, error) { return fsys.Open(fe.path) }
		switch {
		case isEnter(key) && fe.e.IsDir():
			return a.push(fsScreen(label, fsys, fe.path))
		case isEnter(key) && fe.e.Type().IsRegular() && strings.EqualFold(path.Ext(fe.path), ".vhdx"):
			return a.run("reading "+fe.path, func() (doMsg, error) {
				f, err := fsys.Open(fe.path)
				if err != nil {
					return nil, err
				}
				rs, ok := f.(io.ReadSeeker)
				if !ok {
					return nil, errors.New("this filesystem cannot seek in files")
				}
				v, err := openVHDX(readerAt(rs))
				if err != nil {
					return nil, err
				}
				d, err := openDisk(v, v.Size())
				if err != nil {
					return nil, err
				}
				return func(a *app) tea.Cmd { return a.push(partitionsScreen(label, fe.path, d)) }, nil
			})
		case (isEnter(key) || key == "v") && fe.e.Type().IsRegular():
			return previewCmd(a, fe.path, open)
		case key == "s" && fe.e.Type().IsRegular():
			var size uint64
			if info, err := fe.e.Info(); err == nil {
				size = uint64(info.Size())
			}
			return saveForm(a, fe.path, size, open)
		}
		return nil
	}
	return s
}

// debugf appends to the file named by PBSTUI_DEBUG, for reports about
// guest disks that cannot be reproduced locally.
func debugf(format string, a ...any) {
	if p := os.Getenv("PBSTUI_DEBUG"); p != "" {
		if f, err := os.OpenFile(p, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
			fmt.Fprintf(f, format+"\n", a...)
			f.Close()
		}
	}
}
