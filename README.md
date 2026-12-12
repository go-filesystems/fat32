<p align="center"><img src="https://raw.githubusercontent.com/go-filesystems/brand/main/social/go-filesystems-fat32.png" alt="go-filesystems/fat32" width="720"></p>

# fat32

[![Go Reference](https://pkg.go.dev/badge/github.com/go-filesystems/fat32.svg)](https://pkg.go.dev/github.com/go-filesystems/fat32)
[![License: BSD-3-Clause](https://img.shields.io/badge/License-BSD%203--Clause-blue.svg)](https://opensource.org/licenses/BSD-3-Clause)
[![CI](https://github.com/go-filesystems/fat32/actions/workflows/ci.yml/badge.svg)](https://github.com/go-filesystems/fat32/actions/workflows/ci.yml)

Pure-Go read/write access to FAT32 filesystem images — no root privileges, no external tools, no CGO.

Supports bare filesystem images and MBR/GPT partitioned disks, full directory traversal, file mutation and filesystem creation.

## Support summary

| Feature | Status | Notes |
|---|---:|---|
| Open / Close | ✅ | Supports bare images and partitioned disks |
| Format | ✅ | Creates FAT32 images |
| ReadFile | ✅ | Full file reads supported |
| Read at an offset | ✅ | `OpenFile(path)` → `io.ReaderAt` + `Size()` (`filesystem.Opener` / `filesystem.File`) |
| Write at an offset | ✅ | `OpenFile(path)` → `io.WriterAt` + `Truncate` + `Sync` (`filesystem.WritableFile`) |
| WriteFile | ✅ | Full file writes supported |
| MkDir / Delete / Rename | ✅ | Directory operations supported |
| ReadLink / Symlinks | ⚠️ No | FAT32 has no POSIX symlinks |
| Volume label | ✅ | `Label` / `SetLabel` (`filesystem.Labeller`) |
| Truncate | ✅ | `Truncate(path, newSize)` (`filesystem.Truncater`) |
| Timestamps (set) | ✅ | `Chtimes(path, atime, mtime)`: mtime written to 2 s (rounded down), atime as the local date; birth time untouched; a zero time leaves the field unchanged; local year outside 1980-2107 is refused with `*TimeRangeError` (`errors.Is(err, ErrTimeOutOfRange)`), nothing written. Read back by mtools `mdir`, volume accepted by `fsck_msdos`. The driver is a `filesystem.MetadataSetter` (what SMB/NFS/SFTP servers probe for): `Chmod` and `Chown` return `ErrNotSupported` (wraps `errors.ErrUnsupported`), since FAT has no mode bits or owners |
| Timestamps (read) | ✅ | `Times(path)` (`filesystem.TimesReader`): mtime 2 s, atime a date (24 h), birth time 10 ms, no ctime; local wall clock (`time.Local`); an all-zero or invalid field is "not recorded". Checked against entries written by `newfs_msdos` + mtools `mcopy -m` |
| Grow / Shrink / Resize | ✅ | `filesystem.Resizer` — `Resize` dispatches to `Grow` or `Shrink` |
| Partitioned images | ✅ | MBR/GPT supported |
| FAT12 / FAT16 (read) | ✅ | `Open` / `OpenReader` read what `newfs_msdos -F 12\|16` and `mkfs.vfat` make below ~33 MiB, including `OpenFile` + `ReadAt`; see [FAT12 and FAT16](#fat12-and-fat16) |
| FAT12 / FAT16 (write) | ✅ | everything, including `Resize`/`Grow`/`Shrink` while the FAT type holds (the FAT grows in place when it must; `ErrResizeFAT` otherwise; `CopyResized` makes an other-type copy); the fixed root cannot grow, a full root refuses creates; see [FAT12 and FAT16](#fat12-and-fat16) |
| fsck-clean images | ✅ | `fsck_msdos -n` (macOS) and `fsck.vfat -n` (dosfstools) exit 0 on what the driver writes: `..` of a directory under the root holds cluster 0, and the FSInfo free count and next-free hint are exact at format and kept current (written after each directory write and on `Close`; counted once per open, never per allocation, and never trusted from the image) |

## FAT12 and FAT16

One driver reads all three variants (`Info.Type` is `FAT12`, `FAT16` or
`FAT32`). The rules, from Microsoft's FAT specification (fatgen103) and checked
against Linux `fs/fat/inode.c`:

- a boot sector with `BPB_FATSz16 == 0` has the FAT32 layout (Linux does the
  same); otherwise the variant is decided by the **count of data clusters**
  alone, never by the `FAT12`/`FAT16` label: below 4085 is FAT12, below 65525
  is FAT16, and a FAT12/16 layout claiming more is refused;
- the root directory of FAT12/16 is a fixed region of `BPB_RootEntCnt` entries
  right after the FATs, not a cluster chain (`Info.RootCluster` is 0,
  `Info.RootDirOffset` is the region); `..` of a first-level directory holds
  cluster 0;
- FAT12 entries are 12 bits packed (`offset = N + N/2`, odd `N` the high 12
  bits), and one may straddle a sector boundary; end of chain is `>= 0xFF8` /
  `>= 0xFFF8`, bad cluster `0xFF7` / `0xFFF7`;
- all geometry is computed in 64 bits and checked against the volume, so a
  forged `BytsPerSec`, `NumFATs`, `RootEntCnt` or sector count is an error on
  a 32-bit host too.

**Writing works too** (since v0.7.0): `WriteFile`, `MkDir`, `DeleteFile`,
`DeleteDir`, `Rename`, `Truncate`, `SetLabel`, and `File.WriteAt`/`Truncate`.

- 12-bit entries are written as a read-modify-write of the packed word, so the
  neighbouring entry is kept, a sector-straddling entry is no special case, and
  every FAT copy (`NumFATs`) is written. There is no FSInfo sector and none is
  written. Allocation stays inside the volume, below the bad-cluster mark.
- The fixed root directory never grows. When it is full (long-name entries
  count against `BPB_RootEntCnt`), a create or rename into it fails with
  `directory is full` and the volume is unchanged.
- A failed write does not leave a chain dangling: new data is written before
  the old chain is freed, a directory entry is removed before its clusters are
  freed, and a shrink writes the entry first. The worst an interruption leaves
  is clusters in use that nothing references (fsck reclaims them).
- **`Resize`, `Grow` and `Shrink` work on FAT12/16 while the volume keeps its
  FAT type** (sizes are whole sectors). `Shrink` refuses while a cluster past
  the new end is in use (nothing is relocated) and leaves the FAT at its size.
  `Grow` works even when the FAT must get bigger (v0.10.0): the FAT is made
  bigger and the fixed root and the data shift forward by the difference, from
  the end backwards, in 64 KiB chunks; cluster numbers do not change, so no
  FAT entry, directory entry or chain is rewritten. `BPB_TotSec16` is used
  while the sector count fits 16 bits, else `BPB_TotSec32`. Refused, with
  `errors.Is(err, ErrResizeFAT)` and nothing changed: a resize that would
  change the type (`ErrResizeType`: "growing to N clusters would make this
  FAT16 volume FAT32; copy it into a new image of that size with
  CopyResized"), a grow too small to keep the clusters the volume has once its
  FAT has grown, zero or negative sizes, sizes not a multiple of the sector
  size, and sector counts beyond 32 bits. **Crash safety** (v0.11.0): a grow
  that does not need a bigger FAT, and a shrink, leave the old or the new size
  at any interruption (the boot sector is written last on grow, first on
  shrink). A grow that moves the layout (FAT12/16/32) is journaled and rolled
  forward: it records its progress in the last sector of the image, and the next
  `Open` / `OpenReader` over a writer finishes an interrupted grow before it
  serves the volume, so every interruption ends as the old volume (the record
  was never written) or the grown one, fsck-clean, every file intact. Until
  that `Open`, a tool that does not know the record (`fsck_msdos`, the kernel)
  sees a half-moved layout between the first move and the boot-sector
  write. Over a read-only reader an interrupted volume is refused
  (`ErrReadOnlyReader`). A grow too small to leave the record a free sector
  past the moved layout is refused (`ErrGrowTooSmall`). With a backing store
  that has `Sync`, each chunk of 256 KiB or more is flushed around its record;
  below that the order holds for a process crash or an I/O error, not a power
  loss mid-move. `CopyResized` never touches `src` at all.
- **`CopyResized` does what an in-place resize cannot** (v0.9.0): another FAT
  type, or a grow that leaves `src` untouched. `CopyResized(dst, size, src, CopyConfig{})`
  formats `dst` fresh at `size` (the FAT type follows from the cluster count as
  in `mkfs.fat`; `CopyConfig.Type` forces FAT12/16/32, and an impossible
  combination is refused), then copies the whole tree of `src`: names (long ones
  too), directories, contents, attributes, timestamps and the label. `src` is
  only read, so it is unchanged on success and on failure. A tree that does not
  fit (`ErrCopyNoFit`) or a root with more entries than a FAT12/16 fixed root
  (`ErrCopyRootFull`, naming both counts) is refused before `dst` is written; if
  a write fails half-way the error is returned and the boot sector of `dst` is
  cleared so it is not taken for a volume.

The test images in `testdata/` were formatted by `newfs_msdos` and populated by
mtools (`testdata/mkfixtures`). After every mutation scenario the image is
checked by `fsck_msdos -n` (or `fsck.vfat -n`), a structural checker, equality
of the FAT copies, and, for one scenario, mtools and a read-only OS mount.
`FuzzOpenFAT1216` drives the read surface and `FuzzWriteFAT1216` a random
sequence of mutations; both corpora are committed.

## Untrusted input

An image is attacker-controlled data. Every allocation a value in the image can
size is bounded before it happens, and a hostile image gets an error, not an
out-of-memory kill:

- a cluster buffer is allocated only after the cluster's last byte has been
  read, so a small file declaring 512 KiB clusters costs nothing to probe;
- the logical sector size is 512..4096 (Linux `fat_read_bpb`); the field is a
  `uint16`, and 32768-byte sectors made every cluster buffer 4 MiB;
- a directory is at most 65536 entries of 32 bytes, 2 MiB (Linux
  `FAT_MAX_DIR_SIZE`), however large the cluster;
- a long file name is at most 255 characters (20 entries of 13); a longer run
  of long-name entries is not gathered and the file keeps its short name. The
  parsers used to prepend each entry to everything gathered so far, so a
  2 MiB directory of long-name entries copied about 55 GB;
- `Resize` reads the first FAT only after proving the whole FAT is in the
  image (a 128 GiB FAT claim allocated 137 GB before this).

- every cluster number read from the image (a directory entry's start cluster,
  a FAT link, the root cluster) is checked against the valid range
  `2..CountofClusters+1` (fatgen103) before a FAT index or a data offset is
  computed from it: a forged entry is refused instead of making `DeleteFile`,
  `WriteFile` or `Truncate` write inside the FAT or past the volume. `Open`
  refuses a root cluster outside the volume and a volume with no data cluster;
- an entry whose name holds `/`, `\` or NUL is not listed;
- `Rename` follows rename(2): a file cannot replace a directory, a directory
  cannot replace a file or a non-empty directory, and a directory cannot move
  into itself or one of its descendants.

`FuzzOpenAndRead` drives the read surface and `FuzzHostileWrites` the mutating
one (`WriteFile`, `Truncate`, `MkDir`, `Rename`, `DeleteFile`, `DeleteDir` on a
hostile FAT and root directory); the regression tests are in `bombs_test.go`
and `cluster_bounds_test.go`. CI runs the suite under `GOMEMLIMIT=1GiB` and
runs `govulncheck`.

## Limitations

- FAT32 has no POSIX symlinks, permissions, or ACLs.
- Filename charset and legacy constraints (8.3 compatibility concerns) may apply in some tooling contexts.
- Intended for test and tooling scenarios; not recommended as a production POSIX filesystem.

## Module

```text
github.com/go-filesystems/fat32
```

## Supported operations

| Operation    | Status         |
|--------------|----------------|
| Open / Close | ✅ implemented |
| Format       | ✅ implemented |
| Stat         | ✅ implemented |
| ListDir      | ✅ implemented |
| ReadFile     | ✅ implemented |
| OpenFile     | ✅ implemented (`filesystem.Opener`) |
| WriteAt      | ✅ implemented (`filesystem.WritableFile`, on the `File`) |
| WriteFile    | ✅ implemented |
| MkDir        | ✅ implemented |
| DeleteFile   | ✅ implemented |
| DeleteDir    | ✅ implemented (recursive; the tree is checked first without recursion, and a directory cycle, a directory reachable twice or nesting deeper than `safeio.MaxTreeDepth` is refused with `safeio.ErrCycle` / `ErrTooDeep` before anything is changed) |
| Rename       | ✅ implemented |
| ReadLink     | ⚠️ stub — FAT32 has no symlinks |

## API

`Open` and `Format` return the plain `filesystem.Filesystem` interface (there
is no richer exported `FS` type) — FAT32-specific extras (`Info`,
`PartitionOffset`, volume label, truncate, resize) are reached by
type-asserting to the optional interfaces from
`github.com/go-filesystems/interface`, or to the package's own `Info` getter.

### Format / Open

```go
type FormatConfig struct {
    Label    string
    VolumeID uint32 // 0 = randomly generated
}

func Format(path string, sizeBytes int64, cfg FormatConfig) (filesystem.Filesystem, error)
func Open(imagePath string, partIndex int) (filesystem.Filesystem, error)

// Format without a host file: an image in memory, a WebAssembly page.
// rw must already hold sizeBytes; the metadata regions are zeroed first,
// so a reused buffer is safe.
func FormatImage(rw ReaderWriterAt, sizeBytes int64, cfg FormatConfig) (filesystem.Filesystem, error)
func OpenReader(r io.ReaderAt, size int64) (filesystem.Filesystem, error)
```

### Read / Write

The returned value's `Stat` / `ListDir` / `ReadFile` / `WriteFile` / `MkDir` /
`DeleteFile` / `DeleteDir` / `Rename` are exactly the
[`filesystem.Filesystem`](https://github.com/go-filesystems/interface)
contract — see that package's README for the full signatures.

### FAT32-specific extras (type-assert)

```go
// Read part of a file without materialising all of it: OpenFile resolves the
// FAT chain once (cluster numbers, not data) and then serves byte ranges, so a
// 4 KiB read out of a 4 GiB file costs 4 KiB. Required by anything that mounts
// or exports the volume.
if o, ok := fs.(filesystem.Opener); ok {
    f, err := o.OpenFile("/big.bin")
    if err != nil {
        return err
    }
    defer f.Close()
    buf := make([]byte, 4096)
    n, err := f.ReadAt(buf, 1<<30) // io.ReaderAt semantics, exactly
    _, _ = n, err
    _ = f.Size()                   // from metadata; reads nothing

    // ...and write part of one, in place. Without this a positional write can
    // only be ReadFile + splice + WriteFile: the whole file read, reallocated
    // and written back on every request, so writing a file in blocks is
    // quadratic. Measured over a real NFS mount, 2 MiB in 64 KiB blocks took
    // 23 s (90 kB/s) that way.
    if w, ok := f.(filesystem.WritableFile); ok {
        _, err = w.WriteAt(buf, 1<<30) // io.WriterAt semantics, exactly
        _ = w.Truncate(1 << 20)        // grow zero-fills; shrink frees clusters
        _ = w.Sync()                   // fsync(2) on a file-backed image;
                                       // errors.Is(err, ErrSyncUnsupported) when the backing has no Sync (in-memory image)
    }
}
if l, ok := fs.(filesystem.Labeller); ok {
    _ = l.SetLabel("MYVOL")
}
if t, ok := fs.(filesystem.Truncater); ok {
    _ = t.Truncate("/big.bin", 4096)
}
if r, ok := fs.(filesystem.Resizer); ok {
    _ = r.Resize(newSizeBytes) // dispatches to the package's Grow/Shrink
}
if i, ok := fs.(interface{ Info() Info }); ok {
    fmt.Println(i.Info().ClusterSize())
}
```

## Implements

This package implements the `filesystem.Filesystem` interface defined in
`github.com/go-filesystems/interface`. Callers can treat the value returned
by `Open`/`Format` as a `filesystem.Filesystem` to write generic tooling that
works across the other filesystem modules in this repository.

Example:

```go
import (
    filesystem "github.com/go-filesystems/interface"
    fsfat "github.com/go-filesystems/fat32"
)

f, _ := fsfat.Open("fat32.img", -1)
defer f.Close()
var fs filesystem.Filesystem = f
_, _ = fs.ListDir("/")
```
