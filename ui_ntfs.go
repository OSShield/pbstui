package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"sort"
	"strings"
	"time"

	"www.velocidex.com/golang/go-ntfs/parser"
)

// ntfsFS exposes an NTFS volume as a read-only fs.ReadDirFS. Alternate data
// streams and 8.3 short names are left out.
type ntfsFS struct{ ctx *parser.NTFSContext }

// openNTFS reads the volume at [start, start+size) of a disk. go-ntfs only
// applies an offset to the boot sector, so the volume is windowed instead.
func openNTFS(r io.ReaderAt, start, size int64) (*ntfsFS, error) {
	ctx, err := parser.GetNTFSContext(io.NewSectionReader(r, start, size), 0)
	if err != nil {
		return nil, err
	}
	return &ntfsFS{ctx}, nil
}

func (n *ntfsFS) entry(p string) (*parser.MFT_ENTRY, error) {
	root, err := n.ctx.GetMFT(5)
	if err != nil || p == "." {
		return root, err
	}
	return root.Open(n.ctx, p)
}

func (n *ntfsFS) ReadDir(p string) ([]fs.DirEntry, error) {
	e, err := n.entry(p)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var out []fs.DirEntry
	for _, fi := range parser.ListDir(n.ctx, e) {
		if fi.IsSlack || strings.Contains(fi.Name, ":") || seen[fi.Name] || fi.Name == "." {
			continue
		}
		seen[fi.Name] = true
		out = append(out, ntfsEntry{fi})
	}
	return out, nil
}

func (n *ntfsFS) Open(p string) (fs.File, error) {
	e, err := n.entry(p)
	if err != nil {
		return nil, err
	}
	infos := parser.Stat(n.ctx, e)
	if len(infos) == 0 {
		return nil, fs.ErrNotExist
	}
	if infos[0].IsDir {
		return nil, errors.New("is a directory")
	}
	rr, err := openData(n.ctx, e)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	return ntfsFile{io.NewSectionReader(rr, 0, infos[0].Size), ntfsEntry{infos[0]}}, nil
}

// openData reads the unnamed $DATA stream. go-ntfs's OpenStream follows at
// most 21 VCN segments, and a big fragmented file (a years-old VHDX) has
// more; everything past them silently reads as zeros.
func openData(ctx *parser.NTFSContext, e *parser.MFT_ENTRY) (io.ReaderAt, error) {
	var segs []*parser.NTFS_ATTRIBUTE
	for _, a := range e.EnumerateAttributes(ctx) {
		if a.Type().Value == parser.ATTR_TYPE_DATA && a.Name() == "" && !a.IsResident() {
			segs = append(segs, a)
		}
	}
	if len(segs) == 0 || parser.IsCompressed(segs[0].Flags()) {
		return parser.OpenStream(ctx, e, parser.ATTR_TYPE_DATA, parser.WILDCARD_STREAM_ID, parser.WILDCARD_STREAM_NAME)
	}
	sort.Slice(segs, func(i, j int) bool { return segs[i].Runlist_vcn_start() < segs[j].Runlist_vcn_start() })
	var runs []*parser.Run
	for _, a := range segs {
		runs = append(runs, a.RunList()...)
	}
	debugf("ntfs: %d data segments, %d runs, size=%d initialized=%d", len(segs), len(runs), segs[0].Actual_size(), segs[0].Initialized_size())
	// ponytail: clusters past the initialized size read raw instead of as zeros.
	return parser.NewUncompressedRangeReader(runs, ctx.ClusterSize, ctx.DiskReader, parser.IsSparse(segs[0].Flags())), nil
}

type ntfsFile struct {
	*io.SectionReader
	e ntfsEntry
}

func (f ntfsFile) Stat() (fs.FileInfo, error) { return f.e, nil }
func (f ntfsFile) Close() error               { return nil }

// ntfsEntry is both the fs.DirEntry and fs.FileInfo of one NTFS file.
type ntfsEntry struct{ fi *parser.FileInfo }

func (e ntfsEntry) Name() string               { return e.fi.Name }
func (e ntfsEntry) IsDir() bool                { return e.fi.IsDir }
func (e ntfsEntry) Type() fs.FileMode          { return e.Mode().Type() }
func (e ntfsEntry) Info() (fs.FileInfo, error) { return e, nil }
func (e ntfsEntry) Size() int64                { return e.fi.Size }
func (e ntfsEntry) ModTime() time.Time         { return e.fi.Mtime }
func (e ntfsEntry) Sys() any                   { return e.fi }
func (e ntfsEntry) Mode() fs.FileMode {
	if e.fi.IsDir {
		return fs.ModeDir | 0o555
	}
	return 0o444
}
