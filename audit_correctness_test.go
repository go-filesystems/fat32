package filesystem_fat32

import (
	"bytes"
	"encoding/binary"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-volumes/safeio"
)

func newTestVolume(t *testing.T) (*fat32FS, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "v.img")
	fsys, err := Format(path, 32<<20, FormatConfig{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { fsys.Close() })
	return fsys.(*fat32FS), path
}

func mustOK(t *testing.T, what string, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
}

// A file cannot replace a directory: the directory's subtree would be orphaned.
func TestRename_FileOverNonEmptyDirRefused(t *testing.T) {
	fs, _ := newTestVolume(t)
	mustOK(t, "WriteFile", fs.WriteFile("/F.TXT", []byte("file"), 0o644))
	mustOK(t, "MkDir", fs.MkDir("/D", 0o755))
	mustOK(t, "WriteFile child", fs.WriteFile("/D/CHILD.TXT", []byte("child"), 0o644))
	if err := fs.Rename("/F.TXT", "/D"); err == nil {
		t.Fatal("a file replaced a non-empty directory")
	}
	got, err := fs.ReadFile("/D/CHILD.TXT")
	mustOK(t, "ReadFile child", err)
	if !bytes.Equal(got, []byte("child")) {
		t.Fatalf("child changed: %q", got)
	}
	if _, err := fs.ReadFile("/F.TXT"); err != nil {
		t.Fatalf("source lost after a refused rename: %v", err)
	}
}

func TestRename_FileOverEmptyDirRefused(t *testing.T) {
	fs, _ := newTestVolume(t)
	mustOK(t, "WriteFile", fs.WriteFile("/F.TXT", []byte("f"), 0o644))
	mustOK(t, "MkDir", fs.MkDir("/D", 0o755))
	if err := fs.Rename("/F.TXT", "/D"); err == nil {
		t.Fatal("a file replaced a directory")
	}
}

func TestRename_DirOverFileRefused(t *testing.T) {
	fs, _ := newTestVolume(t)
	mustOK(t, "WriteFile", fs.WriteFile("/F.TXT", []byte("f"), 0o644))
	mustOK(t, "MkDir", fs.MkDir("/D", 0o755))
	if err := fs.Rename("/D", "/F.TXT"); err == nil {
		t.Fatal("a directory replaced a file")
	}
}

func TestRename_DirOverNonEmptyDirRefused(t *testing.T) {
	fs, _ := newTestVolume(t)
	mustOK(t, "MkDir A", fs.MkDir("/A", 0o755))
	mustOK(t, "MkDir B", fs.MkDir("/B", 0o755))
	mustOK(t, "WriteFile", fs.WriteFile("/B/X.TXT", []byte("x"), 0o644))
	if err := fs.Rename("/A", "/B"); err == nil {
		t.Fatal("a directory replaced a non-empty directory")
	}
	// A deleted entry and "." / ".." slots do not make a directory non-empty.
	mustOK(t, "DeleteFile", fs.DeleteFile("/B/X.TXT"))
	mustOK(t, "Rename over emptied dir", fs.Rename("/A", "/B"))
}

func TestRename_DirOverEmptyDirAndFileOverFileStillWork(t *testing.T) {
	fs, _ := newTestVolume(t)
	mustOK(t, "MkDir", fs.MkDir("/A", 0o755))
	mustOK(t, "MkDir", fs.MkDir("/B", 0o755))
	mustOK(t, "Rename dir", fs.Rename("/A", "/B"))
	mustOK(t, "WriteFile", fs.WriteFile("/F1.TXT", []byte("1"), 0o644))
	mustOK(t, "WriteFile", fs.WriteFile("/F2.TXT", []byte("2"), 0o644))
	mustOK(t, "Rename file", fs.Rename("/F1.TXT", "/F2.TXT"))
	got, err := fs.ReadFile("/F2.TXT")
	mustOK(t, "ReadFile", err)
	if string(got) != "1" {
		t.Fatalf("got %q", got)
	}
}

// A directory cannot move into itself or its own descendant.
func TestRename_DirIntoOwnDescendantRefused(t *testing.T) {
	fs, _ := newTestVolume(t)
	mustOK(t, "MkDir A", fs.MkDir("/A", 0o755))
	mustOK(t, "MkDir A/B", fs.MkDir("/A/B", 0o755))
	mustOK(t, "MkDir A/B/C", fs.MkDir("/A/B/C", 0o755))
	if err := fs.Rename("/A", "/A/B/C/A"); err == nil {
		t.Fatal("a directory moved into its own descendant")
	}
	if err := fs.Rename("/A", "/A/X"); err == nil {
		t.Fatal("a directory moved into itself")
	}
	if _, err := fs.ListDir("/A/B/C"); err != nil {
		t.Fatalf("tree damaged: %v", err)
	}
	// A move to a sibling subtree stays legal.
	mustOK(t, "MkDir D", fs.MkDir("/D", 0o755))
	mustOK(t, "legal move", fs.Rename("/A/B", "/D/B"))
}

// A hostile ".." cycle terminates the ancestry walk with a refusal.
func TestCheckNotDescendant_CycleAndErrors(t *testing.T) {
	fs, _ := newTestVolume(t)
	mustOK(t, "MkDir P", fs.MkDir("/P", 0o755))
	mustOK(t, "MkDir P/Q", fs.MkDir("/P/Q", 0o755))
	p := dirClusterOf(t, fs, "/P")
	q := dirClusterOf(t, fs, "/P/Q")
	// Make P's ".." point at Q: P -> Q -> P is a cycle that never reaches root.
	mustOK(t, "setDotDot", fs.setDotDot(p, q))
	// The VisitSet ends the walk after one lap, long before the hop bound.
	if err := fs.checkNotDescendant(0x0FFFFF, q); !errors.Is(err, safeio.ErrCycle) {
		t.Fatalf("cycle err = %v, want safeio.ErrCycle", err)
	}
	if err := fs.checkNotDescendant(5, 0x0FFFFFF0); err == nil {
		t.Fatal("an out-of-volume parent was not refused")
	}
	if err := fs.checkNotDescendant(5, 0); err != nil {
		t.Fatalf("root parent refused: %v", err)
	}
}

func dirClusterOf(t *testing.T, fs *fat32FS, path string) uint32 {
	t.Helper()
	name, parent, err := fs.getParentDir(path)
	mustOK(t, "getParentDir", err)
	buf, err := fs.readDirBuf(parent)
	mustOK(t, "readDirBuf", err)
	start, count, found := fat32FindEntry(buf, name)
	if !found {
		t.Fatalf("%s not found", path)
	}
	e := buf[start+(count-1)*dirEntrySize:]
	return uint32(binary.LittleEndian.Uint16(e[20:22]))<<16 | uint32(binary.LittleEndian.Uint16(e[26:28]))
}

// An entry whose name carries a path separator is not listed (copy joins names
// into destination paths).
func TestParseRootDirMetadata_DropsUnsafeNames(t *testing.T) {
	mk := func(name string) []byte {
		e := make([]byte, 32)
		for i := range e[:11] {
			e[i] = ' '
		}
		copy(e, name)
		e[11] = 0x20
		return e
	}
	var buf []byte
	buf = append(buf, mk("OK      TXT")...)
	buf = append(buf, mk("A/B     TXT")...)
	buf = append(buf, mk("A\\B     TXT")...)
	buf = append(buf, mk("A\x00B     TX")...)
	buf = append(buf, make([]byte, 32)...)
	got := parseRootDirMetadata(buf)
	if len(got) != 1 || got[0].name != "OK.TXT" {
		t.Fatalf("got %+v", got)
	}
}

// NTRes bits 0x08 / 0x10 mean the base name / extension is lower case.
func TestShortName_NTLowercaseFlags(t *testing.T) {
	e := make([]byte, 32)
	copy(e, "README  TXT")
	for _, c := range []struct {
		flags byte
		want  string
	}{{0x00, "README.TXT"}, {0x08, "readme.TXT"}, {0x10, "README.txt"}, {0x18, "readme.txt"}} {
		e[12] = c.flags
		if got := shortName(e); got != c.want {
			t.Errorf("flags %#x: %q, want %q", c.flags, got, c.want)
		}
	}
}

func TestSetFATEntry_RefusesOutsideCluster(t *testing.T) {
	fs, _ := newTestVolume(t)
	for _, c := range []uint32{0, 1, uint32(fs.clusterCount()) + 2, 0x0FFFFFF0} {
		if err := fs.setFATEntry(c, 0); err == nil {
			t.Fatalf("setFATEntry(%d) accepted a cluster outside the volume", c)
		}
	}
}

func TestSetDotDot_ErrorPaths(t *testing.T) {
	fs, _ := newTestVolume(t)
	mustOK(t, "MkDir", fs.MkDir("/D", 0o755))
	dir := dirClusterOf(t, fs, "/D")
	if err := fs.setDotDot(0x0FFFFFF0, 2); err == nil {
		t.Fatal("setDotDot accepted a cluster outside the volume")
	}
	off := fs.clusterAddr(dir) + dirEntrySize
	w := wrapFault(fs)
	w.failReadLo, w.failReadHi = off, off+dirEntrySize
	if err := fs.setDotDot(dir, 2); err == nil {
		t.Fatal("setDotDot ignored a read error")
	}
	w.failReadLo, w.failReadHi = 0, 0
	w.failWriteLo, w.failWriteHi = off, off+dirEntrySize
	if err := fs.setDotDot(dir, 2); err == nil {
		t.Fatal("setDotDot ignored a write error")
	}
}

func TestCheckRenameTarget_DirectCalls(t *testing.T) {
	fs, _ := newTestVolume(t)
	if err := fs.checkRenameTarget(fatAttrDirectory, fatAttrDirectory, 0); err != nil {
		t.Fatalf("a directory with no cluster is empty: %v", err)
	}
	if err := fs.checkRenameTarget(fatAttrDirectory, fatAttrDirectory, 0x0FFFFFF0); err == nil {
		t.Fatal("an unreadable target directory was treated as empty")
	}
}

func TestCheckNotDescendant_UnreadableParent(t *testing.T) {
	fs, _ := newTestVolume(t)
	if err := fs.checkNotDescendant(5, 0x0FFFFFF0); err == nil {
		t.Fatal("an unreadable parent chain was accepted")
	}
}

func TestDataClusterCount_CapsAtFATAndFormatLimit(t *testing.T) {
	fs, _ := newTestVolume(t)
	info := fs.info
	info.SectorsPerCluster = 1
	info.TotalSectors = 0xF0000000
	info.FATSize = 1 << 22
	if got := info.dataClusterCount(); got != maxFAT32Clusters {
		t.Fatalf("count = %d, want the format limit %d", got, int64(maxFAT32Clusters))
	}
	info.FATSize = 1
	if got, want := info.dataClusterCount(), int64(info.BytesPerSector)/4-2; got != want {
		t.Fatalf("count = %d, want %d (FAT capacity)", got, want)
	}
}

// The last cluster of the volume is readable, the first one past it is not
// (fatgen103 section 3.5: MAX = CountofClusters + 1).
func TestFatEntry_BoundaryOfTheVolume(t *testing.T) {
	fs, _ := newTestVolume(t)
	last := uint32(fs.clusterCount()) + 1
	if _, err := fs.fatEntry(last); err != nil {
		t.Fatalf("fatEntry(%d), the last cluster: %v", last, err)
	}
	if _, err := fs.fatEntry(last + 1); err == nil {
		t.Fatalf("fatEntry(%d), one past the volume, was accepted", last+1)
	}
}

func TestSetFATEntry_BoundaryOfTheVolume(t *testing.T) {
	fs, _ := newTestVolume(t)
	last := uint32(fs.clusterCount()) + 1
	mustOK(t, "setFATEntry on the last cluster", fs.setFATEntry(last, 0))
	if err := fs.setFATEntry(last+1, 0); err == nil {
		t.Fatal("setFATEntry accepted the cluster one past the volume")
	}
	if err := fs.setFATEntry(1, 0); err == nil {
		t.Fatal("setFATEntry accepted cluster 1")
	}
	mustOK(t, "setFATEntry on cluster 2", fs.setFATEntry(2, 0))
}

// Every walker refuses a start cluster outside the volume when called directly.
func TestChainWalkers_RefuseStartOutsideVolume(t *testing.T) {
	fs, _ := newTestVolume(t)
	bad := uint32(fs.clusterCount()) + 5
	// The refusal must come from the bound itself, not from a later step.
	// (fatEntry words it alike, so the range "valid 2.." tells clusterOff apart.)
	if _, err := fs.readClusterChain(bad, 100); err == nil || !strings.Contains(err.Error(), "valid 2..") {
		t.Errorf("readClusterChain: %v", err)
	}
	if _, _, err := fs.chainClusters(bad, 100); err == nil || !strings.Contains(err.Error(), "valid 2..") {
		t.Errorf("chainClusters: %v", err)
	}
	if err := fs.writeDirBufChain(bad, make([]byte, 64)); err == nil {
		t.Error("writeDirBufChain accepted an outside start")
	}
	// A refusal that came only from a later step would still have zeroed bytes
	// at a wrapped offset first: the boot sector must be untouched.
	before := make([]byte, 64)
	if _, err := fs.f.ReadAt(before, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := fs.growChain(bad, 1, 2, 10); err == nil {
		t.Error("growChain accepted an outside last cluster")
	}
	after := make([]byte, 64)
	if _, err := fs.f.ReadAt(after, 0); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Error("growChain wrote before refusing an outside cluster")
	}
}

func TestCheckNotDescendant_StopsAtRootAndAtNonDotDot(t *testing.T) {
	fs, _ := newTestVolume(t)
	// cluster 1 is no directory: the walk ends without reading it.
	if err := fs.checkNotDescendant(77, 1); err != nil {
		t.Fatalf("cluster below 2: %v", err)
	}
	dotdot := func(cluster uint32, name string, target uint32) {
		e := make([]byte, dirEntrySize)
		for i := range e[:11] {
			e[i] = ' '
		}
		copy(e, name)
		e[11] = fatAttrDirectory
		binary.LittleEndian.PutUint16(e[20:], uint16(target>>16))
		binary.LittleEndian.PutUint16(e[26:], uint16(target))
		if _, err := fs.f.WriteAt(e, fs.clusterAddr(cluster)+dirEntrySize); err != nil {
			t.Fatal(err)
		}
	}
	// The root's second slot is never followed, even when it looks like "..".
	dotdot(fs.info.RootCluster, "..", 77)
	if err := fs.checkNotDescendant(77, fs.info.RootCluster); err != nil {
		t.Fatalf("root parent followed: %v", err)
	}
	// A directory whose second entry is not ".." ends the walk.
	mustOK(t, "MkDir", fs.MkDir("/D", 0o755))
	d := dirClusterOf(t, fs, "/D")
	dotdot(d, "XX", 77)
	if err := fs.checkNotDescendant(77, d); err != nil {
		t.Fatalf("non-dotdot entry followed: %v", err)
	}
	dotdot(d, "..", 77)
	if err := fs.checkNotDescendant(77, d); err == nil {
		t.Fatal("a real .. entry was not followed")
	}
}

func TestCheckRenameTarget_ClusterBelowTwoIsEmpty(t *testing.T) {
	fs, _ := newTestVolume(t)
	if err := fs.checkRenameTarget(fatAttrDirectory, fatAttrDirectory, 1); err != nil {
		t.Fatalf("cluster 1: %v", err)
	}
}

func TestReadInfo_RefusesVolumeWithoutDataClusters(t *testing.T) {
	_, path := newTestVolume(t)
	fs, err := Open(path, -1)
	mustOK(t, "Open", err)
	info := fs.(*fat32FS).info
	fs.Close()
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], uint32(info.ReservedSectors)+uint32(info.FATCount)*info.FATSize)
	patchBoot(t, path, 32, b[:])
	_, err = Open(path, -1)
	if err == nil {
		t.Fatal("a volume with no data cluster was opened")
	}
	if !strings.Contains(err.Error(), "no data clusters") {
		t.Fatalf("refused for another reason: %v", err)
	}
}

func TestDataClusterCount_FixedRootUsesDataClusters(t *testing.T) {
	info := Info{Type: FAT16, DataClusters: 777}
	if got := info.dataClusterCount(); got != 777 {
		t.Fatalf("got %d, want 777", got)
	}
}

func TestMkDir_WriteFaultOnNewCluster(t *testing.T) {
	fs, _ := newTestVolume(t)
	w := wrapFault(fs)
	// The root is cluster 2; the new directory's cluster is the next free one.
	w.failWriteLo, w.failWriteHi = fs.clusterAddr(3), fs.clusterAddr(3)+int64(fs.info.ClusterSize())*64
	if err := fs.MkDir("/F", 0o755); err == nil {
		t.Fatal("MkDir ignored a failed cluster write")
	}
}
