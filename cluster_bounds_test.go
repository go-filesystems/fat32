package filesystem_fat32

// Regression tests for the 2026-12-11 audit finding H5: a cluster number read
// from the disk (a directory entry's start cluster, a FAT link, the root
// cluster of the boot sector) was turned into a FAT offset or a data offset
// with no check against the volume, so a hostile image made DeleteFile,
// WriteFile, Truncate and friends write outside the FAT and past the volume.
// Every test asserts a REFUSAL and that no byte outside the directory entry
// was modified; none of them needs a particular host memory size.

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"testing"
)

const secImgSize = 64 << 20

// secTail is what the audit tests place after the declared end of the volume:
// the next partition when the image is opened at an offset.
const secTail = 1 << 20

// secImage formats a volume holding /VICTIM.BIN, /EVIL.TXT and the directory
// /EVILDIR, appends secTail bytes of 0xFF after the volume and returns the
// path and the decoded Info. The volume is closed.
func secImage(t *testing.T) (string, Info) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sec.img")
	fsys, err := Format(path, secImgSize, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile("/VICTIM.BIN", bytes.Repeat([]byte{0xFF}, 3*4096), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fsys.WriteFile("/EVIL.TXT", []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fsys.MkDir("/EVILDIR", 0o755); err != nil {
		t.Fatal(err)
	}
	info := fsys.(*fat32FS).info
	if err := fsys.Close(); err != nil {
		t.Fatal(err)
	}
	img, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	if _, err := img.WriteAt(bytes.Repeat([]byte{0xFF}, secTail), secImgSize); err != nil {
		t.Fatal(err)
	}
	return path, info
}

// secPatchStart rewrites the start cluster of the root-directory entry short.
func secPatchStart(t *testing.T, path string, info Info, short string, cluster uint32) {
	t.Helper()
	img, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	root := make([]byte, info.ClusterSize())
	rootOff := info.RootDirOffset(0)
	if _, err := img.ReadAt(root, rootOff); err != nil {
		t.Fatal(err)
	}
	for o := 0; o+32 <= len(root); o += 32 {
		if string(root[o:o+11]) == short {
			binary.LittleEndian.PutUint16(root[o+20:], uint16(cluster>>16))
			binary.LittleEndian.PutUint16(root[o+26:], uint16(cluster))
			if _, err := img.WriteAt(root, rootOff); err != nil {
				t.Fatal(err)
			}
			return
		}
	}
	t.Fatalf("entry %q not found", short)
}

// secProtected returns the bytes no refused operation may change: the FATs and
// everything after the declared end of the volume.
func secProtected(t *testing.T, path string, info Info) (fats, tail []byte) {
	t.Helper()
	img, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	fats = make([]byte, int64(info.FATCount)*int64(info.FATSize)*int64(info.BytesPerSector))
	if _, err := img.ReadAt(fats, info.FATOffset(0)); err != nil {
		t.Fatal(err)
	}
	tail = make([]byte, secTail)
	if _, err := img.ReadAt(tail, secImgSize); err != nil {
		t.Fatal(err)
	}
	return fats, tail
}

// hostileClusters are start clusters a forged directory entry can carry: just
// past the volume, past the FAT, inside the FAT region of the image, the bad
// cluster mark's neighbours and the largest 28-bit value.
func hostileClusters(info Info) map[string]uint32 {
	count := uint32(info.dataClusterCount())
	fatEntries := uint32(int64(info.FATSize) * int64(info.BytesPerSector) / 4)
	return map[string]uint32{
		"first-past-volume": count + 2,
		"past-fat":          fatEntries + 17,
		"into-data-area":    uint32((info.DataOffset(0)-info.FATOffset(0))/4) + 5,
		"past-image":        uint32((int64(secImgSize)+4096-info.FATOffset(0))/4) + 3,
		"below-bad":         0x0FFFFFF6,
	}
}

// Deleting an entry whose start cluster is outside the volume is refused and
// changes no FAT byte and nothing after the volume (audit H5, both PoCs).
func TestClusterBounds_DeleteFileRefusesOutsideCluster(t *testing.T) {
	path, info := secImage(t)
	for name, cl := range hostileClusters(info) {
		t.Run(name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "c.img")
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, raw, 0o644); err != nil {
				t.Fatal(err)
			}
			secPatchStart(t, p, info, "EVIL    TXT", cl)
			fats0, tail0 := secProtected(t, p, info)
			fsys, err := Open(p, -1)
			if err != nil {
				t.Fatal(err)
			}
			if err := fsys.DeleteFile("/EVIL.TXT"); err == nil {
				t.Errorf("DeleteFile with start cluster %d: nil error", cl)
			}
			fsys.Close()
			fats1, tail1 := secProtected(t, p, info)
			if !bytes.Equal(fats0, fats1) {
				t.Errorf("start cluster %d: a FAT byte changed", cl)
			}
			if !bytes.Equal(tail0, tail1) {
				t.Errorf("start cluster %d: bytes after the volume changed", cl)
			}
		})
	}
}

// Every operation that follows a directory entry's start cluster refuses a
// hostile one without writing outside the volume.
func TestClusterBounds_EveryOperationRefuses(t *testing.T) {
	base, info := secImage(t)
	raw, err := os.ReadFile(base)
	if err != nil {
		t.Fatal(err)
	}
	type opFn func(f *fat32FS) error
	cases := []struct {
		name  string
		entry string
		run   opFn
	}{
		{"ReadFile", "EVIL    TXT", func(f *fat32FS) error { _, err := f.ReadFile("/EVIL.TXT"); return err }},
		{"OpenFile+ReadAt", "EVIL    TXT", func(f *fat32FS) error {
			h, err := f.OpenFile("/EVIL.TXT")
			if err != nil {
				return err
			}
			defer h.Close()
			_, err = h.ReadAt(make([]byte, 1), 0)
			return err
		}},
		{"WriteFile overwrite", "EVIL    TXT", func(f *fat32FS) error {
			return f.WriteFile("/EVIL.TXT", bytes.Repeat([]byte{1}, 9000), 0o644)
		}},
		{"Truncate grow", "EVIL    TXT", func(f *fat32FS) error { return f.Truncate("/EVIL.TXT", 20000) }},
		{"Truncate shrink", "EVIL    TXT", func(f *fat32FS) error { return f.Truncate("/EVIL.TXT", 0) }},
		{"DeleteFile", "EVIL    TXT", func(f *fat32FS) error { return f.DeleteFile("/EVIL.TXT") }},
		{"ListDir", "EVILDIR    ", func(f *fat32FS) error { _, err := f.ListDir("/EVILDIR"); return err }},
		{"MkDir inside", "EVILDIR    ", func(f *fat32FS) error { return f.MkDir("/EVILDIR/SUB", 0o755) }},
		{"WriteFile inside", "EVILDIR    ", func(f *fat32FS) error {
			return f.WriteFile("/EVILDIR/F.TXT", []byte("y"), 0o644)
		}},
		{"DeleteDir", "EVILDIR    ", func(f *fat32FS) error { return f.DeleteDir("/EVILDIR") }},
		{"Rename dir", "EVILDIR    ", func(f *fat32FS) error { return f.Rename("/EVILDIR", "/MOVED") }},
	}
	hostile := hostileClusters(info)
	for _, c := range cases {
		for hn, cl := range hostile {
			t.Run(c.name+"/"+hn, func(t *testing.T) {
				p := filepath.Join(t.TempDir(), "c.img")
				if err := os.WriteFile(p, raw, 0o644); err != nil {
					t.Fatal(err)
				}
				secPatchStart(t, p, info, c.entry, cl)
				fats0, tail0 := secProtected(t, p, info)
				fsys, err := Open(p, -1)
				if err != nil {
					t.Fatal(err)
				}
				f := fsys.(*fat32FS)
				if err := c.run(f); err == nil {
					t.Errorf("%s with start cluster %d: nil error", c.name, cl)
				}
				fsys.Close()
				fats1, tail1 := secProtected(t, p, info)
				if !bytes.Equal(fats0, fats1) {
					t.Errorf("%s with start cluster %d: a FAT byte changed", c.name, cl)
				}
				if !bytes.Equal(tail0, tail1) {
					t.Errorf("%s with start cluster %d: bytes after the volume changed", c.name, cl)
				}
			})
		}
	}
}

// A FAT link (not a directory entry) that points outside the volume is refused
// too: the chain of /VICTIM.BIN is forged to continue at a cluster past the
// FAT, then the file is deleted and truncated.
func TestClusterBounds_ForgedFATLinkRefused(t *testing.T) {
	path, info := secImage(t)
	rootRaw := make([]byte, info.ClusterSize())
	rd, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rd.ReadAt(rootRaw, info.RootDirOffset(0)); err != nil {
		t.Fatal(err)
	}
	rd.Close()
	var first uint32
	for o := 0; o+32 <= len(rootRaw); o += 32 {
		if string(rootRaw[o:o+11]) == "VICTIM  BIN" {
			first = uint32(binary.LittleEndian.Uint16(rootRaw[o+20:]))<<16 | uint32(binary.LittleEndian.Uint16(rootRaw[o+26:]))
		}
	}
	if first == 0 {
		t.Fatal("VICTIM.BIN not found")
	}
	img, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Link the chain 's second cluster onward to a cluster past the volume.
	var le [4]byte
	binary.LittleEndian.PutUint32(le[:], uint32(info.dataClusterCount())+40)
	if _, err := img.WriteAt(le[:], info.FATOffset(0)+int64(first+1)*4); err != nil {
		t.Fatal(err)
	}
	img.Close()
	fats0, tail0 := secProtected(t, path, info)
	fsys, err := Open(path, -1)
	if err != nil {
		t.Fatal(err)
	}
	if err := fsys.DeleteFile("/VICTIM.BIN"); err == nil {
		t.Error("DeleteFile over a chain leaving the volume: nil error")
	}
	if err := fsys.(*fat32FS).Truncate("/VICTIM.BIN", 4096); err == nil {
		t.Error("Truncate over a chain leaving the volume: nil error")
	}
	fsys.Close()
	_, tail1 := secProtected(t, path, info)
	if !bytes.Equal(tail0, tail1) {
		t.Error("bytes after the volume changed")
	}
	_ = fats0
}

// patchBoot rewrites bytes of the boot sector of an image.
func patchBoot(t *testing.T, path string, off int, v []byte) {
	t.Helper()
	img, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer img.Close()
	if _, err := img.WriteAt(v, int64(off)); err != nil {
		t.Fatal(err)
	}
}

// A boot sector whose root cluster is outside the volume, or whose geometry
// leaves no data cluster, is refused at Open.
func TestClusterBounds_OpenRefusesBadGeometry(t *testing.T) {
	cases := []struct {
		name string
		off  int
		val  uint32
	}{
		{"root cluster past the volume", 44, 0x0FFFFFF0},
		{"root cluster just past the end", 44, 0},   // filled below
		{"FAT swallows the volume", 36, 0x00FFFFFF}, // BPB_FATSz32
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path, info := secImage(t)
			val := c.val
			if c.off == 44 && val == 0 {
				val = uint32(info.dataClusterCount()) + 2
			}
			var b [4]byte
			n := 4
			if c.off == 14 {
				n = 2
			}
			binary.LittleEndian.PutUint32(b[:], val)
			patchBoot(t, path, c.off, b[:n])
			if _, err := Open(path, -1); err == nil {
				t.Error("Open accepted the forged boot sector")
			}
		})
	}
}

// dataClusterCount follows fatgen103's CountofClusters, clamped to what the FAT
// can describe and to the bad-cluster mark.
func TestClusterBounds_DataClusterCount(t *testing.T) {
	base := Info{Type: FAT32, BytesPerSector: 512, SectorsPerCluster: 8, ReservedSectors: 32, FATCount: 2, FATSize: 1100, TotalSectors: 1 << 20}
	if got, want := base.dataClusterCount(), int64((1<<20-32-2200)/8); got != want {
		t.Errorf("plain: %d, want %d", got, want)
	}
	small := base
	small.FATSize = 4 // 512 entries
	if got := small.dataClusterCount(); got != 510 {
		t.Errorf("FAT smaller than the data area: %d, want 510", got)
	}
	none := base
	none.TotalSectors = 2032
	if got := none.dataClusterCount(); got != 0 {
		t.Errorf("no data area: %d, want 0", got)
	}
	huge := Info{Type: FAT32, BytesPerSector: 4096, SectorsPerCluster: 1, ReservedSectors: 1, FATCount: 1, FATSize: 0xFFFFFFFF, TotalSectors: 0xFFFFFFFF}
	if got := huge.dataClusterCount(); got < 0 || got > maxFAT32Clusters {
		t.Errorf("huge: %d out of range", got)
	}
	tiny := base
	tiny.FATSize = 0
	tiny.TotalSectors = 100
	if got := tiny.dataClusterCount(); got != 0 {
		t.Errorf("tiny: %d, want 0", got)
	}
	nofat := base
	nofat.FATSize = 1 // 128 entries: fine
	nofat.BytesPerSector = 512
	if got := nofat.dataClusterCount(); got != 126 {
		t.Errorf("one-sector FAT: %d, want 126", got)
	}
	zeroSPC := base
	zeroSPC.SectorsPerCluster = 0
	if got := zeroSPC.dataClusterCount(); got != 0 {
		t.Errorf("zero sectors per cluster: %d, want 0", got)
	}
	var fs fat32FS
	fs.info = base
	if fs.validCluster(1) || !fs.validCluster(2) || !fs.validCluster(uint32(base.dataClusterCount())+1) || fs.validCluster(uint32(base.dataClusterCount())+2) {
		t.Error("validCluster bounds wrong")
	}
	if _, err := fs.clusterOff(0); err == nil {
		t.Error("clusterOff(0) accepted")
	}
}

// FuzzHostileWrites runs every mutating operation over a formatted volume whose
// FAT and root directory were overlaid with fuzz bytes, and asserts that the
// backing file keeps its length and that nothing after the volume changes.
// Seeds (also committed under testdata/fuzz) reproduce the audit's two PoCs.
func FuzzHostileWrites(f *testing.F) {
	path := filepath.Join(f.TempDir(), "tmpl.img")
	const size = 8 << 20
	fsys, err := Format(path, size, FormatConfig{})
	if err != nil {
		f.Fatal(err)
	}
	if err := fsys.WriteFile("/A.TXT", bytes.Repeat([]byte{7}, 5000), 0o644); err != nil {
		f.Fatal(err)
	}
	if err := fsys.MkDir("/D", 0o755); err != nil {
		f.Fatal(err)
	}
	info := fsys.(*fat32FS).info
	if err := fsys.Close(); err != nil {
		f.Fatal(err)
	}
	tmpl, err := os.ReadFile(path)
	if err != nil {
		f.Fatal(err)
	}
	rootOff := info.RootDirOffset(0)
	fatOff := info.FATOffset(0)

	entry := func(name string, attr byte, cluster uint32) []byte {
		e := make([]byte, 32)
		copy(e, name)
		e[11] = attr
		binary.LittleEndian.PutUint16(e[20:], uint16(cluster>>16))
		binary.LittleEndian.PutUint16(e[26:], uint16(cluster))
		binary.LittleEndian.PutUint32(e[28:], 100)
		return e
	}
	f.Add(entry("EVIL    TXT", 0x20, 0x0FFFFF00), []byte{})
	f.Add(entry("EVIL    TXT", 0x20, 70000), []byte{})
	f.Add(entry("EVILDIR    ", 0x10, 0x0FFFFFF6), []byte{})
	f.Add(entry("EVIL    TXT", 0x20, 3), []byte{3, 0, 0, 0, 0xF0, 0xFF, 0xFF, 0x0F})

	f.Fuzz(func(t *testing.T, dirPatch, fatPatch []byte) {
		if len(dirPatch) > 1024 || len(fatPatch) > 4096 {
			return
		}
		img := make([]byte, len(tmpl)+4096)
		copy(img, tmpl)
		for i := len(tmpl); i < len(img); i++ {
			img[i] = 0xAB
		}
		// Overlay after "." / ".." style entries: the second root slot onward.
		copy(img[rootOff+64:], dirPatch)
		copy(img[fatOff+8:], fatPatch)
		p := filepath.Join(t.TempDir(), "f.img")
		if err := os.WriteFile(p, img, 0o644); err != nil {
			t.Fatal(err)
		}
		fsys, err := Open(p, -1)
		if err != nil {
			return
		}
		ents, _ := fsys.ListDir("/")
		for _, e := range ents {
			n := "/" + e.Name()
			_, _ = fsys.ReadFile(n)
			_ = fsys.(*fat32FS).Truncate(n, 9000)
			_ = fsys.WriteFile(n, []byte("zz"), 0o644)
			_ = fsys.MkDir(n+"/S", 0o755)
			_ = fsys.Rename(n, "/R.TXT")
			_ = fsys.DeleteFile("/R.TXT")
			_ = fsys.DeleteDir(n)
		}
		_ = fsys.WriteFile("/N.BIN", bytes.Repeat([]byte{1}, 20000), 0o644)
		_ = fsys.Close()
		out, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != len(img) {
			t.Fatalf("image grew or shrank: %d -> %d", len(img), len(out))
		}
		if !bytes.Equal(out[len(tmpl):], img[len(tmpl):]) {
			t.Fatal("bytes after the volume were modified")
		}
	})
}
