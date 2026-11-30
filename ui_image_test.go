package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// makeDiskImage builds a 64 MiB GPT image: a FAT32 EFI partition and an ext4
// root holding etc/hostname and a symlink.
func makeDiskImage(t *testing.T) string {
	t.Helper()
	for _, tool := range []string{"sfdisk", "mkfs.vfat", "mkfs.ext4"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dir := t.TempDir()
	img := filepath.Join(dir, "disk.img")
	f, err := os.Create(img)
	if err != nil {
		t.Fatal(err)
	}
	f.Truncate(64 << 20)
	f.Close()
	root := filepath.Join(dir, "root")
	os.MkdirAll(filepath.Join(root, "etc"), 0o755)
	os.WriteFile(filepath.Join(root, "etc", "hostname"), []byte("guest\n"), 0o644)
	os.Symlink("hostname", filepath.Join(root, "etc", "link"))
	cmds := [][]string{
		{"sfdisk", "--no-reread", "--no-tell-kernel", img},
		{"mkfs.vfat", "-F", "32", "--offset", "2048", img, "16384"},
		{"mkfs.ext4", "-q", "-E", "offset=" + fmt.Sprint(18432*512), "-d", root, img, "40M"},
	}
	for _, c := range cmds {
		cmd := exec.Command(c[0], c[1:]...)
		if c[0] == "sfdisk" {
			cmd.Stdin = strings.NewReader("label: gpt\nstart=2048, size=16384, type=uefi, name=EFI\nstart=18432, size=81920, type=linux, name=root\n")
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", c, err, out)
		}
	}
	return img
}

func TestBrowseDiskImage(t *testing.T) {
	f, err := os.Open(makeDiskImage(t))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	st, _ := f.Stat()
	d, err := openDisk(f, st.Size())
	if err != nil {
		t.Fatal(err)
	}
	parts := partitionsScreen("snap", "disk.img.fidx", d)
	if len(parts.items) != 2 || parts.items[1].detail != "40.0 MiB · root" {
		t.Fatalf("partitions: %+v", parts.items)
	}
	fsys, err := d.GetFilesystem(2)
	if err != nil {
		t.Fatal(err)
	}
	s := fsScreen("x", fsys, ".")
	var names []string
	for _, it := range s.items {
		names = append(names, it.label)
	}
	if !strings.Contains(strings.Join(names, " "), "etc/") {
		t.Fatalf("root listing: %v", names)
	}
	s = fsScreen("x", fsys, "etc")
	if len(s.items) != 2 || s.items[0].label != "hostname" || s.items[1].detail != "symlink" {
		t.Fatalf("etc listing: %+v", s.items)
	}
	rc, err := fsys.Open(s.items[0].data.(fsEntry).path)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := io.ReadAll(rc)
	if string(got) != "guest\n" {
		t.Fatalf("hostname = %q", got)
	}
	if fat, err := d.GetFilesystem(1); err != nil || len(fsScreen("x", fat, ".").items) != 0 {
		t.Fatalf("EFI partition: %v", err)
	}
}

// makeNTFSImage formats a 20 MiB NTFS volume holding Hello.txt.
func makeNTFSImage(t *testing.T) string {
	t.Helper()
	for _, tool := range []string{"mkntfs", "ntfscp"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dir := t.TempDir()
	img := filepath.Join(dir, "ntfs.img")
	f, _ := os.Create(img)
	f.Truncate(20 << 20)
	f.Close()
	src := filepath.Join(dir, "hello.txt")
	os.WriteFile(src, []byte("hello ntfs\n"), 0o644)
	big := filepath.Join(dir, "big.bin")
	os.WriteFile(big, bytes.Repeat([]byte("0123456789abcdef"), 1<<14), 0o644) // 256 KiB: non-resident
	for _, c := range [][]string{{"mkntfs", "-F", "-Q", "-L", "win", img}, {"ntfscp", img, src, "Hello.txt"}, {"ntfscp", img, big, "big.bin"}} {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", c, err, out)
		}
	}
	return img
}

func TestBrowseNTFS(t *testing.T) {
	img := makeNTFSImage(t)
	dir := filepath.Dir(img)
	f, err := os.Open(img)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	d, err := openDisk(f, 20<<20)
	if err != nil {
		t.Fatal(err)
	}
	if len(partitionsScreen("snap", "ntfs.img.fidx", d).items) != 1 {
		t.Fatal("expected a whole-disk entry")
	}
	fsys, err := guestFS(d, 0)
	if err != nil {
		t.Fatal(err)
	}
	s := fsScreen("x", fsys, ".")
	var hello *fsEntry
	for _, it := range s.items {
		if fe, ok := it.data.(fsEntry); ok && fe.e.Name() == "Hello.txt" && strings.HasPrefix(it.detail, "11 B") {
			hello = &fe
		}
		if strings.Contains(it.label, ":") {
			t.Fatalf("stream listed as a file: %s", it.label)
		}
	}
	if hello == nil {
		t.Fatalf("listing: %+v", s.items)
	}
	rc, err := fsys.Open(hello.path)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(rc); string(got) != "hello ntfs\n" {
		t.Fatalf("content = %q", got)
	}
	if _, err := fsys.ReadDir("$Extend"); err != nil {
		t.Fatalf("subdirectory: %v", err)
	}

	// The same volume inside a GPT partition, as on a real VM disk.
	gpt := filepath.Join(dir, "gpt.img")
	g, _ := os.Create(gpt)
	g.Truncate(24 << 20)
	g.Close()
	for _, c := range [][]string{
		{"dd", "if=" + img, "of=" + gpt, "bs=512", "seek=2048", "conv=notrunc", "status=none"},
		{"sfdisk", "--no-reread", "--no-tell-kernel", gpt},
	} {
		cmd := exec.Command(c[0], c[1:]...)
		if c[0] == "sfdisk" {
			cmd.Stdin = strings.NewReader("label: gpt\nstart=2048, size=40960, type=EBD0A0A2-B9E5-4433-87C0-68B6B72699C7, name=\"Basic data partition\"\n")
		}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%v: %v\n%s", c, err, out)
		}
	}
	g, _ = os.Open(gpt)
	defer g.Close()
	d, err = openDisk(g, 24<<20)
	if err != nil {
		t.Fatal(err)
	}
	fsys, err = guestFS(d, 1)
	if err != nil {
		t.Fatal(err)
	}
	rc, err = fsys.Open("hello.txt") // NTFS lookups are case-insensitive
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(rc); string(got) != "hello ntfs\n" {
		t.Fatalf("content in partition = %q", got)
	}
	rc, err = fsys.Open("big.bin") // non-resident: read through the run list
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(rc); !bytes.Equal(got, bytes.Repeat([]byte("0123456789abcdef"), 1<<14)) {
		t.Fatalf("big.bin: %d bytes, wrong content", len(got))
	}
}

// writeVHDX wraps raw in a dynamic VHDX with 1 MiB blocks, laid out per the
// spec: metadata region at 1 MiB, BAT at 2 MiB, log at 3 MiB, payload blocks
// from 4 MiB. All-zero blocks are left unallocated (state ZERO). With
// withLog, the last block's BAT entry is written only to the log, as it is
// in an image captured while its VM ran.
func writeVHDX(t *testing.T, path string, raw []byte, withLog bool) {
	t.Helper()
	const block = 1 << 20
	blocks := (len(raw) + block - 1) / block
	buf := make([]byte, 4<<20, 4<<20+blocks*block) // appends must not move the slices below
	copy(buf, "vhdxfile")
	for _, off := range []int{64 << 10, 128 << 10} {
		h := buf[off:]
		copy(h, "head")
		binary.LittleEndian.PutUint64(h[8:], uint64(off>>16)) // sequence: the second header wins
		if withLog {
			copy(h[48:], "log-guid-16bytes")
			binary.LittleEndian.PutUint32(h[68:], 1<<20)
			binary.LittleEndian.PutUint64(h[72:], 3<<20)
		}
	}
	rt := buf[192<<10:]
	copy(rt, "regi")
	binary.LittleEndian.PutUint32(rt[8:], 2)
	entry := func(i int, guid []byte, off uint64, length uint32) {
		e := rt[16+32*i:]
		copy(e, guid)
		binary.LittleEndian.PutUint64(e[16:], off)
		binary.LittleEndian.PutUint32(e[24:], length)
	}
	entry(0, vhdxMetaRegion, 1<<20, 128<<10)
	entry(1, vhdxBATRegion, 2<<20, 1<<20)
	meta := buf[1<<20:]
	copy(meta, "metadata")
	binary.LittleEndian.PutUint16(meta[10:], 3)
	item := func(i int, guid []byte, off, length uint32) []byte {
		e := meta[32+32*i:]
		copy(e, guid)
		binary.LittleEndian.PutUint32(e[16:], off)
		binary.LittleEndian.PutUint32(e[20:], length)
		return meta[off : off+length]
	}
	fp := item(0, vhdxFileParams, 64<<10, 8)
	binary.LittleEndian.PutUint32(fp, block)
	binary.LittleEndian.PutUint64(item(1, vhdxDiskSize, 64<<10+8, 8), uint64(len(raw)))
	binary.LittleEndian.PutUint32(item(2, vhdxLogicalSecSz, 64<<10+16, 4), 512)
	bat := buf[2<<20:]
	last := -1
	for i := 0; i < blocks; i++ {
		data := raw[i*block : min((i+1)*block, len(raw))]
		if bytes.Count(data, []byte{0}) == len(data) {
			binary.LittleEndian.PutUint64(bat[8*i:], 2) // ZERO
			continue
		}
		binary.LittleEndian.PutUint64(bat[8*i:], uint64(len(buf))|6)
		buf = append(buf, data...)
		buf = append(buf, make([]byte, block-len(data))...)
		last = i
	}
	if withLog {
		// Move the last block's entry into a log entry rewriting its BAT sector.
		sectorOff := (8 * last) &^ 4095
		sector := append([]byte(nil), bat[sectorOff:sectorOff+4096]...)
		binary.LittleEndian.PutUint64(bat[8*last:], 2)
		le := buf[3<<20:]
		copy(le, "loge")
		binary.LittleEndian.PutUint32(le[8:], 8192) // entry length
		binary.LittleEndian.PutUint64(le[16:], 7)   // sequence
		binary.LittleEndian.PutUint32(le[24:], 1)   // descriptors
		copy(le[32:], "log-guid-16bytes")
		d := le[64:]
		copy(d, "desc")
		copy(d[4:], sector[4092:]) // trailing bytes
		copy(d[8:], sector[:8])    // leading bytes
		binary.LittleEndian.PutUint64(d[16:], uint64(2<<20+sectorOff))
		binary.LittleEndian.PutUint64(d[24:], 7)
		ds := le[4096:]
		copy(ds, "data")
		copy(ds[8:], sector[8:4092])
		binary.LittleEndian.PutUint32(le[4:], crc32.Checksum(le[:8192], crc32c))
		// A stale entry from an earlier log session must be ignored.
		copy(le[8192:], "loge")
		copy(le[8192+32:], "other-log-guid!!")
		// So must an older entry behind the tail: its zero descriptor covers
		// payload that was written after it was retired.
		st := le[16384:]
		copy(st, "loge")
		binary.LittleEndian.PutUint32(st[8:], 4096)
		binary.LittleEndian.PutUint32(st[12:], 16384) // tail: itself
		binary.LittleEndian.PutUint64(st[16:], 6)
		binary.LittleEndian.PutUint32(st[24:], 1)
		copy(st[32:], "log-guid-16bytes")
		copy(st[64:], "zero")
		binary.LittleEndian.PutUint64(st[64+8:], uint64(len(raw)))
		binary.LittleEndian.PutUint64(st[64+16:], 4<<20)
		binary.LittleEndian.PutUint32(st[4:], crc32.Checksum(st[:4096], crc32c))
	}
	if err := os.WriteFile(path, buf, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestVHDX(t *testing.T) {
	raw, err := os.ReadFile(makeNTFSImage(t))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	os.Mkdir(filepath.Join(dir, "root"), 0o755)
	vpath := filepath.Join(dir, "root", "guest.vhdx")
	for _, withLog := range []bool{true, false} {
		writeVHDX(t, vpath, raw, withLog)
		f, err := os.Open(vpath)
		if err != nil {
			t.Fatal(err)
		}
		v, err := openVHDX(f)
		if err != nil {
			t.Fatalf("log=%v: %v", withLog, err)
		}
		got, err := io.ReadAll(io.NewSectionReader(v, 0, v.Size()))
		f.Close()
		if err != nil || !bytes.Equal(got, raw) {
			t.Fatalf("log=%v: vhdx content differs (err %v)", withLog, err)
		}
	}

	// The VHDX inside an ext4 guest filesystem, opened the way the UI does.
	if _, err := exec.LookPath("mkfs.ext4"); err != nil {
		t.Skip("mkfs.ext4 not installed")
	}
	ext := filepath.Join(dir, "ext4.img")
	if out, err := exec.Command("mkfs.ext4", "-q", "-d", filepath.Join(dir, "root"), ext, "40M").CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4: %v\n%s", err, out)
	}
	ef, _ := os.Open(ext)
	defer ef.Close()
	d, err := openDisk(ef, 40<<20)
	if err != nil {
		t.Fatal(err)
	}
	fsys, err := guestFS(d, 0)
	if err != nil {
		t.Fatal(err)
	}
	gf, err := fsys.Open("guest.vhdx")
	if err != nil {
		t.Fatal(err)
	}
	v, err := openVHDX(readerAt(gf.(io.ReadSeeker)))
	if err != nil {
		t.Fatal(err)
	}
	inner, err := openDisk(v, v.Size())
	if err != nil {
		t.Fatal(err)
	}
	ntfs, err := guestFS(inner, 0)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := ntfs.Open("Hello.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(rc); string(got) != "hello ntfs\n" {
		t.Fatalf("nested content = %q", got)
	}
}

// TestVHDXext4 covers a WSL-style ext4.vhdx: a bare ext4 filesystem, no
// partition table, inside a dynamic VHDX.
func TestVHDXext4(t *testing.T) {
	if _, err := exec.LookPath("mkfs.ext4"); err != nil {
		t.Skip("mkfs.ext4 not installed")
	}
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "root", "home", "me"), 0o755)
	os.WriteFile(filepath.Join(dir, "root", "home", "me", ".bashrc"), []byte("export WSL=1\n"), 0o644)
	ext := filepath.Join(dir, "ext4.img")
	if out, err := exec.Command("mkfs.ext4", "-q", "-d", filepath.Join(dir, "root"), ext, "40M").CombinedOutput(); err != nil {
		t.Fatalf("mkfs.ext4: %v\n%s", err, out)
	}
	raw, _ := os.ReadFile(ext)
	vpath := filepath.Join(dir, "ext4.vhdx")
	writeVHDX(t, vpath, raw, false)
	f, _ := os.Open(vpath)
	defer f.Close()
	v, err := openVHDX(f)
	if err != nil {
		t.Fatal(err)
	}
	d, err := openDisk(v, v.Size())
	if err != nil {
		t.Fatal(err)
	}
	if items := partitionsScreen("s", "ext4.vhdx", d).items; len(items) != 1 || items[0].label != "whole disk" {
		t.Fatalf("partitions: %+v", items)
	}
	fsys, err := guestFS(d, 0)
	if err != nil {
		t.Fatal(err)
	}
	rc, err := fsys.Open("home/me/.bashrc")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(rc); string(got) != "export WSL=1\n" {
		t.Fatalf("content = %q", got)
	}
}

// TestExt4Journal reproduces a snapshot of a running system: a file's inode
// table block reached the journal but not its home location, which reads as
// zeros. debugfs journals the correct block; dd then zeroes it on disk.
func TestExt4Journal(t *testing.T) {
	for _, tool := range []string{"mkfs.ext4", "debugfs", "dd"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s not installed", tool)
		}
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "root")
	os.MkdirAll(root, 0o755)
	os.WriteFile(filepath.Join(root, "new.txt"), []byte("new content\n"), 0o644)
	img := filepath.Join(dir, "j.img")
	f, _ := os.Create(img)
	f.Truncate(512 << 20)
	f.Close()
	run := func(c ...string) string {
		out, err := exec.Command(c[0], c[1:]...).CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %v\n%s", c, err, out)
		}
		return string(out)
	}
	run("mkfs.ext4", "-q", "-b", "4096", "-J", "size=128", "-d", root, img) // 128 MiB: one extent of exactly 32768 blocks
	m := regexp.MustCompile(`at block (\d+)`).FindStringSubmatch(run("debugfs", "-R", "imap new.txt", img))
	if m == nil {
		t.Fatal("imap gave no block")
	}
	blk := m[1]
	run("dd", "if="+img, "of="+filepath.Join(dir, "blk"), "bs=4096", "skip="+blk, "count=1", "status=none")
	os.WriteFile(filepath.Join(dir, "cmds"), []byte("jo\njw -b "+blk+" "+filepath.Join(dir, "blk")+"\njc\n"), 0o644)
	run("debugfs", "-w", "-f", filepath.Join(dir, "cmds"), img)
	run("dd", "if=/dev/zero", "of="+img, "bs=4096", "seek="+blk, "count=1", "conv=notrunc", "status=none")

	f, _ = os.Open(img)
	defer f.Close()
	d, err := openDisk(f, 512<<20)
	if err != nil {
		t.Fatal(err)
	}
	if raw, err := d.GetFilesystem(0); err != nil {
		t.Fatal(err)
	} else if _, err := raw.ReadDir("."); err == nil || !strings.Contains(err.Error(), "checksum") {
		t.Fatalf("without replay the zeroed inode should fail: %v", err)
	}
	fsys, err := guestFS(d, 0)
	if err != nil {
		t.Fatal(err)
	}
	if items := fsScreen("x", fsys, ".").items; len(items) != 2 || items[1].label != "new.txt" {
		t.Fatalf("listing: %+v", items)
	}
	rc, err := fsys.Open("new.txt")
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(rc); string(got) != "new content\n" {
		t.Fatalf("content = %q", got)
	}
}
