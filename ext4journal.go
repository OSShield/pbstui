package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
)

// ext4 journal (jbd2) replay. A snapshot of a running system holds metadata
// that reached the journal but not yet its home blocks: inodes read as
// zeros, directories miss entries. Committed transactions are applied as an
// overlay, read lazily from the journal itself.

const jbd2Magic = 0xC03B3998

type journaled struct {
	jblock int64 // journal block holding the data
	escape bool  // first 4 bytes were replaced by zeros in the journal
}

type ext4Overlay struct {
	disk    io.ReaderAt
	start   int64 // filesystem offset on disk
	bs      int64
	extents []extent // journal file layout
	blocks  map[int64]journaled
}

type extent struct{ logical, length, physical int64 }

// ext4Journal returns disk with the committed, unwritten journal
// transactions of the ext4 filesystem at start applied, or nil when there
// is no ext4 filesystem there or its journal is clean.
func ext4Journal(disk io.ReaderAt, start int64) (io.ReaderAt, error) {
	sb := make([]byte, 1024)
	if _, err := disk.ReadAt(sb, start+1024); err != nil || binary.LittleEndian.Uint16(sb[0x38:]) != 0xEF53 {
		return nil, nil
	}
	le := binary.LittleEndian
	if le.Uint32(sb[0x5C:])&0x4 == 0 { // no journal
		return nil, nil
	}
	o := &ext4Overlay{disk: disk, start: start, bs: 1024 << le.Uint32(sb[0x18:]), blocks: map[int64]journaled{}}
	// Journal inode (8) from the inode table of group 0, falling back to the
	// superblock's backup copy of its i_block.
	gdt := int64(le.Uint32(sb[0x14:])) + 1
	descSize := int64(32)
	if le.Uint32(sb[0x60:])&0x80 != 0 { // 64bit
		descSize = int64(le.Uint16(sb[0xFE:]))
	}
	gd := make([]byte, descSize)
	if _, err := disk.ReadAt(gd, start+gdt*o.bs); err != nil {
		return nil, err
	}
	table := int64(le.Uint32(gd[8:]))
	if descSize >= 64 {
		table |= int64(le.Uint32(gd[0x28:])) << 32
	}
	ino := make([]byte, 0x28+60)
	if _, err := disk.ReadAt(ino, start+table*o.bs+7*int64(le.Uint16(sb[0x58:]))); err != nil {
		return nil, err
	}
	var err error
	if o.extents, err = o.extentTree(ino[0x28:]); err != nil && sb[0xFD] == 1 {
		o.extents, err = o.extentTree(sb[0x10C : 0x10C+60]) // superblock backup of i_block
	}
	if err != nil {
		return nil, fmt.Errorf("ext4: journal extents: %w", err)
	}

	jsb, err := o.journalBlock(0)
	if err != nil {
		return nil, err
	}
	be := binary.BigEndian
	if be.Uint32(jsb) != jbd2Magic || (be.Uint32(jsb[4:]) != 3 && be.Uint32(jsb[4:]) != 4) {
		return nil, errors.New("ext4: bad journal superblock")
	}
	if int64(be.Uint32(jsb[12:])) != o.bs {
		return nil, errors.New("ext4: journal block size differs from the filesystem's")
	}
	maxlen, first := int64(be.Uint32(jsb[16:])), int64(be.Uint32(jsb[20:]))
	seq, blk := be.Uint32(jsb[24:]), int64(be.Uint32(jsb[28:]))
	debugf("ext4: start=%d bs=%d journal maxlen=%d first=%d seq=%d s_start=%d incompat=%#x extents=%d", start, o.bs, maxlen, first, seq, blk, be.Uint32(jsb[40:]), len(o.extents))
	if blk == 0 {
		return nil, nil // clean journal
	}
	incompat := be.Uint32(jsb[40:])
	is64, csumV3 := incompat&2 != 0, incompat&0x10 != 0
	tagSize := 8
	switch {
	case csumV3:
		tagSize = 16
	case is64:
		tagSize = 12
	}
	next := func(b int64) int64 {
		if b++; b >= maxlen {
			return first
		}
		return b
	}

	type tag struct {
		fsblock int64
		j       journaled
	}
	type txn struct {
		seq  uint32
		tags []tag
	}
	var txns []txn
	revoked := map[int64]uint32{} // fs block -> last revoking transaction
	var cur txn
	for i := int64(0); i < maxlen; i++ { // bounded: the ring can hold at most maxlen blocks
		h, err := o.journalBlock(blk)
		if err != nil {
			return nil, err
		}
		if be.Uint32(h) != jbd2Magic || be.Uint32(h[8:]) != seq {
			debugf("ext4: scan stops at journal block %d: magic=%#x type=%d seq=%d (wanted %d) extents=%+v", blk, be.Uint32(h), be.Uint32(h[4:]), be.Uint32(h[8:]), seq, o.extents)
			if i == 0 && os.Getenv("PBSTUI_DEBUG") != "" { // diagnostics: where does the log actually resume?
				for k, b := int64(1), next(blk); k < maxlen; k, b = k+1, next(b) {
					if h, err := o.journalBlock(b); err == nil && be.Uint32(h) == jbd2Magic {
						debugf("ext4: next block with journal magic: %d (type=%d seq=%d), %d blocks on", b, be.Uint32(h[4:]), be.Uint32(h[8:]), k)
						break
					}
				}
			}
			break
		}
		switch be.Uint32(h[4:]) {
		case 1: // descriptor: tags, then one data block per tag
			blk = next(blk)
			for off := 12; off+tagSize <= len(h)-4; {
				t := h[off:]
				fsblock := int64(be.Uint32(t))
				var flags uint32
				if csumV3 {
					flags = be.Uint32(t[4:])
					fsblock |= int64(be.Uint32(t[8:])) << 32
				} else {
					flags = uint32(be.Uint16(t[6:]))
					if is64 {
						fsblock |= int64(be.Uint32(t[8:])) << 32
					}
				}
				cur.tags = append(cur.tags, tag{fsblock, journaled{blk, flags&1 != 0}})
				blk = next(blk)
				off += tagSize
				if flags&2 == 0 { // not SAME_UUID: a uuid follows
					off += 16
				}
				if flags&8 != 0 { // LAST_TAG
					break
				}
			}
			continue
		case 2: // commit
			cur.seq = seq
			txns = append(txns, cur)
			cur = txn{}
			seq++
		case 5: // revoke
			count := int(be.Uint32(h[12:]))
			size := 4
			if is64 {
				size = 8
			}
			for off := 16; off+size <= count && off+size <= len(h); off += size {
				var b int64
				if is64 {
					b = int64(be.Uint64(h[off:]))
				} else {
					b = int64(be.Uint32(h[off:]))
				}
				revoked[b] = seq
			}
		default:
			i = maxlen
		}
		blk = next(blk)
	}
	for _, t := range txns {
		for _, tg := range t.tags {
			if r, ok := revoked[tg.fsblock]; ok && t.seq <= r {
				continue
			}
			o.blocks[tg.fsblock] = tg.j
		}
	}
	debugf("ext4: %d committed transactions, %d revoked, %d blocks to overlay", len(txns), len(revoked), len(o.blocks))
	if len(o.blocks) == 0 {
		return nil, nil
	}
	return o, nil
}

// extentTree flattens the extent tree rooted at an inode's i_block.
func (o *ext4Overlay) extentTree(node []byte) ([]extent, error) {
	le := binary.LittleEndian
	if le.Uint16(node) != 0xF30A {
		return nil, errors.New("not an extent tree")
	}
	entries, depth := int(le.Uint16(node[2:])), le.Uint16(node[6:])
	if 12+12*entries > len(node) {
		return nil, errors.New("extent node overflow")
	}
	var out []extent
	for i := 0; i < entries; i++ {
		e := node[12+12*i:]
		if depth == 0 {
			length := int64(le.Uint16(e[4:]))
			if length > 32768 { // uninitialized extent
				length -= 32768
			}
			out = append(out, extent{int64(le.Uint32(e)), length,
				int64(le.Uint16(e[6:]))<<32 | int64(le.Uint32(e[8:]))})
			continue
		}
		child := make([]byte, o.bs)
		leaf := int64(le.Uint16(e[8:]))<<32 | int64(le.Uint32(e[4:]))
		if _, err := o.disk.ReadAt(child, o.start+leaf*o.bs); err != nil {
			return nil, err
		}
		sub, err := o.extentTree(child)
		if err != nil {
			return nil, err
		}
		out = append(out, sub...)
	}
	return out, nil
}

func (o *ext4Overlay) journalBlock(j int64) ([]byte, error) {
	for _, e := range o.extents {
		if j >= e.logical && j < e.logical+e.length {
			b := make([]byte, o.bs)
			_, err := o.disk.ReadAt(b, o.start+(e.physical+j-e.logical)*o.bs)
			return b, err
		}
	}
	return nil, fmt.Errorf("ext4: journal block %d is outside the journal file (%d extents)", j, len(o.extents))
}

func (o *ext4Overlay) ReadAt(p []byte, off int64) (int, error) {
	n, err := o.disk.ReadAt(p, off)
	rel := off - o.start
	for b := rel / o.bs; b*o.bs < rel+int64(n); b++ {
		j, ok := o.blocks[b]
		if !ok {
			continue
		}
		data, jerr := o.journalBlock(j.jblock)
		if jerr != nil {
			return n, jerr
		}
		if j.escape {
			binary.BigEndian.PutUint32(data, jbd2Magic)
		}
		bstart := o.start + b*o.bs
		lo, hi := max(bstart, off), min(bstart+o.bs, off+int64(n))
		copy(p[lo-off:hi-off], data[lo-bstart:hi-bstart])
	}
	return n, err
}
