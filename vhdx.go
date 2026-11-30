package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"sort"
	"sync"
)

// vhdx reads a fixed or dynamic VHDX image: the block allocation table maps
// each virtual block to a file offset, or to zeros when it was never
// written. Differencing disks (with a parent) are refused.
type vhdx struct {
	f          io.ReaderAt
	size       int64
	blockSize  int64
	chunkRatio int64 // payload blocks per sector-bitmap entry in the BAT
	bat        []uint64
}

// GUIDs as stored on disk (first three fields little-endian).
var (
	vhdxBATRegion    = []byte{0x66, 0x77, 0xC2, 0x2D, 0x23, 0xF6, 0x00, 0x42, 0x9D, 0x64, 0x11, 0x5E, 0x9B, 0xFD, 0x4A, 0x08}
	vhdxMetaRegion   = []byte{0x06, 0xA2, 0x7C, 0x8B, 0x90, 0x47, 0x9A, 0x4B, 0xB8, 0xFE, 0x57, 0x5F, 0x05, 0x0F, 0x88, 0x6E}
	vhdxFileParams   = []byte{0x37, 0x67, 0xA1, 0xCA, 0x36, 0xFA, 0x43, 0x4D, 0xB3, 0xB6, 0x33, 0xF0, 0xAA, 0x44, 0xE7, 0x6B}
	vhdxDiskSize     = []byte{0x24, 0x42, 0xA5, 0x2F, 0x1B, 0xCD, 0x76, 0x48, 0xB2, 0x11, 0x5D, 0xBE, 0xD8, 0x3B, 0xF4, 0xB8}
	vhdxLogicalSecSz = []byte{0x1D, 0xBF, 0x41, 0x81, 0x6F, 0xA9, 0x09, 0x47, 0xBA, 0x47, 0xF2, 0x33, 0xA8, 0xFA, 0xAB, 0x5F}
)

func openVHDX(f io.ReaderAt) (*vhdx, error) {
	var id [8]byte
	if _, err := f.ReadAt(id[:], 0); err != nil || string(id[:]) != "vhdxfile" {
		return nil, errors.New("not a VHDX file")
	}
	f, err := replayLog(f)
	if err != nil {
		return nil, err
	}
	// Region table (its copy at 256 KiB is only for recovery).
	rt := make([]byte, 64<<10)
	if _, err := f.ReadAt(rt, 192<<10); err != nil {
		return nil, fmt.Errorf("vhdx: region table: %w", err)
	}
	if string(rt[:4]) != "regi" {
		return nil, errors.New("vhdx: bad region table signature")
	}
	n := int(binary.LittleEndian.Uint32(rt[8:]))
	if n > 2047 {
		return nil, errors.New("vhdx: too many regions")
	}
	var batOff, metaOff int64
	var batLen, metaLen int
	for i := 0; i < n; i++ {
		e := rt[16+32*i:]
		off, length := int64(binary.LittleEndian.Uint64(e[16:])), int(binary.LittleEndian.Uint32(e[24:]))
		switch {
		case bytes.Equal(e[:16], vhdxBATRegion):
			batOff, batLen = off, length
		case bytes.Equal(e[:16], vhdxMetaRegion):
			metaOff, metaLen = off, length
		}
	}
	if batOff == 0 || metaOff == 0 {
		return nil, errors.New("vhdx: BAT or metadata region missing")
	}

	meta := make([]byte, metaLen)
	if _, err := f.ReadAt(meta, metaOff); err != nil {
		return nil, fmt.Errorf("vhdx: metadata: %w", err)
	}
	if string(meta[:8]) != "metadata" {
		return nil, errors.New("vhdx: bad metadata signature")
	}
	v := &vhdx{f: f}
	var sectorSize int64 = 512
	for i, cnt := 0, int(binary.LittleEndian.Uint16(meta[10:])); i < cnt && 32+32*i+32 <= len(meta); i++ {
		e := meta[32+32*i:]
		off, length := int(binary.LittleEndian.Uint32(e[16:])), int(binary.LittleEndian.Uint32(e[20:]))
		if off+length > len(meta) {
			return nil, errors.New("vhdx: metadata item out of range")
		}
		item := meta[off : off+length]
		switch {
		case bytes.Equal(e[:16], vhdxFileParams):
			v.blockSize = int64(binary.LittleEndian.Uint32(item))
			if binary.LittleEndian.Uint32(item[4:])&2 != 0 {
				return nil, errors.New("vhdx: differencing disks (with a parent) are not supported")
			}
		case bytes.Equal(e[:16], vhdxDiskSize):
			v.size = int64(binary.LittleEndian.Uint64(item))
		case bytes.Equal(e[:16], vhdxLogicalSecSz):
			sectorSize = int64(binary.LittleEndian.Uint32(item))
		}
	}
	if v.blockSize < 1<<20 || v.blockSize&(v.blockSize-1) != 0 || v.size == 0 || sectorSize == 0 {
		return nil, errors.New("vhdx: bad block size, sector size or disk size")
	}
	v.chunkRatio = (1 << 23) * sectorSize / v.blockSize
	blocks := (v.size + v.blockSize - 1) / v.blockSize
	entries := blocks + (blocks+v.chunkRatio-1)/v.chunkRatio
	if int64(batLen) < entries*8 {
		return nil, errors.New("vhdx: BAT shorter than the disk needs")
	}
	raw := make([]byte, entries*8)
	if _, err := f.ReadAt(raw, batOff); err != nil {
		return nil, fmt.Errorf("vhdx: BAT: %w", err)
	}
	v.bat = make([]uint64, entries)
	states := map[uint64]int{}
	for i := range v.bat {
		v.bat[i] = binary.LittleEndian.Uint64(raw[8*i:])
		states[v.bat[i]&7]++
	}
	debugf("vhdx: size=%d block=%d sector=%d chunkRatio=%d entries=%d states=%v", v.size, v.blockSize, sectorSize, v.chunkRatio, entries, states)
	return v, nil
}

func (v *vhdx) Size() int64 { return v.size }

func (v *vhdx) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("vhdx: negative offset")
	}
	n := 0
	for n < len(p) && off < v.size {
		block := off / v.blockSize
		within := off % v.blockSize
		want := min(int64(len(p)-n), v.blockSize-within, v.size-off)
		entry := v.bat[block+block/v.chunkRatio]
		var err error
		switch state := entry & 7; state {
		case 6: // fully present
			_, err = v.f.ReadAt(p[n:n+int(want)], int64(entry&^0xFFFFF)+within)
		case 7:
			return n, errors.New("vhdx: partially present block in a differencing disk")
		default: // not present, undefined, zero, unmapped
			debugf("vhdx: block %d state %d read as zeros (offset %d)", block, state, off)
			clear(p[n : n+int(want)])
		}
		if err != nil && !(errors.Is(err, io.EOF) && n+int(want) <= len(p)) {
			return n, err
		}
		n += int(want)
		off += want
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// readerAt gives random access to a guest file: directly when the
// filesystem offers it, else by seeking under a lock.
func readerAt(f io.ReadSeeker) io.ReaderAt {
	if ra, ok := f.(io.ReaderAt); ok {
		return ra
	}
	return &seekReaderAt{f: f}
}

type seekReaderAt struct {
	mu sync.Mutex
	f  io.ReadSeeker
}

func (s *seekReaderAt) ReadAt(p []byte, off int64) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.f.Seek(off, io.SeekStart); err != nil {
		return 0, err
	}
	return io.ReadFull(s.f, p)
}

// --- log replay -------------------------------------------------------------
//
// Metadata writes (BAT entries, headers) go through a log that is replayed
// when the image is next opened. An image captured while its VM ran has
// unreplayed entries; without them, freshly allocated blocks read as zeros.

var crc32c = crc32.MakeTable(crc32.Castagnoli)

// logReader overlays the 4 KiB sectors rewritten by the log on the file.
type logReader struct {
	f       io.ReaderAt
	sectors map[int64][]byte // file offset (4 KiB aligned) -> content
}

func (l *logReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := l.f.ReadAt(p, off)
	for s := off &^ 4095; s < off+int64(n); s += 4096 {
		if data, ok := l.sectors[s]; ok {
			lo, hi := max(s, off), min(s+4096, off+int64(n))
			copy(p[lo-off:hi-off], data[lo-s:hi-s])
		}
	}
	return n, err
}

// replayLog returns f with the active log applied. The log is a ring of
// entries (header sector, then one data sector per "desc" descriptor);
// valid entries carrying the header's LogGuid are applied in sequence order.
func replayLog(f io.ReaderAt) (io.ReaderAt, error) {
	var hdr []byte
	for _, off := range []int64{64 << 10, 128 << 10} {
		h := make([]byte, 4096)
		if _, err := f.ReadAt(h, off); err != nil || string(h[:4]) != "head" {
			continue
		}
		if hdr == nil || binary.LittleEndian.Uint64(h[8:]) > binary.LittleEndian.Uint64(hdr[8:]) {
			hdr = h
		}
	}
	if hdr == nil {
		return nil, errors.New("vhdx: no valid header")
	}
	logGUID := hdr[48:64]
	debugf("vhdx: header seq=%d logGuid=%x logLen=%d", binary.LittleEndian.Uint64(hdr[8:]), logGUID, binary.LittleEndian.Uint32(hdr[68:]))
	if bytes.Equal(logGUID, make([]byte, 16)) || os.Getenv("PBSTUI_NO_VHDX_LOG") != "" {
		return f, nil // clean: no log to replay
	}
	logLen := int64(binary.LittleEndian.Uint32(hdr[68:]))
	logOff := int64(binary.LittleEndian.Uint64(hdr[72:]))
	if logLen == 0 || logLen > 64<<20 || logLen%4096 != 0 {
		return nil, fmt.Errorf("vhdx: bad log length %d", logLen)
	}
	log := make([]byte, logLen)
	if _, err := f.ReadAt(log, logOff); err != nil {
		return nil, fmt.Errorf("vhdx: log: %w", err)
	}

	type entry struct {
		seq uint64
		off int64
	}
	var entries []entry
	for off := int64(0); off < logLen; off += 4096 {
		e := log[off:]
		if string(e[:4]) != "loge" || !bytes.Equal(e[32:48], logGUID) {
			continue
		}
		length := int64(binary.LittleEndian.Uint32(e[8:]))
		if length < 4096 || length%4096 != 0 || length > logLen {
			continue
		}
		// The entry may wrap around the ring; checksum it with the field zeroed.
		body := ringSlice(log, off, length)
		want := binary.LittleEndian.Uint32(body[4:])
		clear(body[4:8])
		if crc32.Checksum(body, crc32c) != want {
			continue
		}
		entries = append(entries, entry{binary.LittleEndian.Uint64(e[16:]), off})
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].seq < entries[j].seq })
	// Only the active region is replayed: from the Tail the newest entry
	// names up to that entry. Older entries are superseded by later direct
	// writes, and their zero descriptors would wipe live data.
	if len(entries) > 0 {
		tail := int64(binary.LittleEndian.Uint32(log[entries[len(entries)-1].off+12:]))
		for i, en := range entries {
			if en.off == tail {
				entries = entries[i:]
				break
			}
			if i == len(entries)-1 {
				return nil, errors.New("vhdx: log tail entry not found")
			}
		}
		for i := 1; i < len(entries); i++ {
			if entries[i].seq != entries[i-1].seq+1 {
				return nil, errors.New("vhdx: gap in log sequence")
			}
		}
	}
	debugf("vhdx: %d active log entries", len(entries))

	lr := &logReader{f: f, sectors: map[int64][]byte{}}
	zeros := make([]byte, 4096)
	for _, en := range entries {
		e := ringSlice(log, en.off, int64(binary.LittleEndian.Uint32(log[en.off+8:])))
		count := int(binary.LittleEndian.Uint32(e[24:]))
		if 64+32*count > len(e) {
			return nil, errors.New("vhdx: log entry descriptors out of range")
		}
		data := 4096 // first data sector follows the descriptor sectors
		for i := 0; i < count; i++ {
			d := e[64+32*i:]
			fileOff := int64(binary.LittleEndian.Uint64(d[16:]))
			debugf("vhdx: log seq=%d %s fileOff=%d len=%d", en.seq, d[:4], fileOff, binary.LittleEndian.Uint64(d[8:]))
			switch string(d[:4]) {
			case "zero":
				n := int64(binary.LittleEndian.Uint64(d[8:]))
				if n > 1<<30 {
					return nil, errors.New("vhdx: log zero descriptor too large")
				}
				for s := int64(0); s < n; s += 4096 {
					lr.sectors[fileOff+s] = zeros
				}
			case "desc":
				if data+4096 > len(e) {
					return nil, errors.New("vhdx: log data sector out of range")
				}
				sec := e[data : data+4096]
				data += 4096
				if string(sec[:4]) != "data" {
					return nil, errors.New("vhdx: bad log data sector")
				}
				out := make([]byte, 4096)
				copy(out, d[8:16])         // leading bytes
				copy(out[8:], sec[8:4092]) // 4084 data bytes
				copy(out[4092:], d[4:8])   // trailing bytes
				lr.sectors[fileOff] = out
			default:
				return nil, errors.New("vhdx: bad log descriptor")
			}
		}
	}
	return lr, nil
}

// ringSlice copies length bytes starting at off from a ring buffer.
func ringSlice(ring []byte, off, length int64) []byte {
	out := make([]byte, length)
	n := copy(out, ring[off:])
	copy(out[n:], ring[:length-int64(n)])
	return out
}
