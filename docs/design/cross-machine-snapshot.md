# What a snapshot costs

🎯T72.1, prototype P1 of [cross-machine.md](cross-machine.md) section 6. The
code is `snapshot.go` (what is in the tree) and `workspace.go` (bring another
directory to it). Everything ran on the Mac, against a second directory.

The prototype was initially measured on the M4 Max on 2026-12-26 with:

    CV_SNAPSHOT_MEASURE=$HOME/a:$HOME/b go test -run TestMeasureSnapshot -v .

Each step loads its caches from disk, as a new cv process would, and covers
everything: taking the snapshot, fetching, writing, and saving the record.
CPU includes git. After each step the test compared every file of the copy
with its source, byte for byte, and checked that there were no others.

| Tree | Step | Files | Written | Bytes moved | Wall s | CPU s | Load average |
|---|---|---|---|---|---|---|---|
| cv | first copy | 160 | 160 | 1,933,408 | 1.08 | 0.11 | 96 |
| cv | unchanged | 160 | 0 | 0 | 0.05 | 0.01 | 96 |
| cv | ten files edited | 160 | 10 | 102,959 | 0.09 | 0.02 | 90 |
| sqlpipe | first copy | 571 | 571 | 34,190,035 | 8.37 | 0.67 | 84 |
| sqlpipe | unchanged | 571 | 0 | 0 | 0.09 | 0.05 | 84 |
| sqlpipe | ten files edited | 571 | 10 | 1,190,337 | 0.30 | 0.04 | 76 |
| jevons | first copy | 3,531 | 3,531 | 93,080,851 | 23.35 | 2.60 | 82 |
| jevons | unchanged | 3,531 | 0 | 0 | 0.15 | 0.10 | 80 |
| jevons | ten files edited | 3,531 | 10 | 75,281 | 0.13 | 0.10 | 103 |
| spyder | first copy | 45,383 | 45,383 | 461,051,446 | 77.33 | 36.84 | 205 |
| spyder | unchanged | 45,383 | 0 | 0 | 1.57 | 1.56 | 230 |
| spyder | ten files edited | 45,383 | 10 | 24,581 | 2.51 | 2.44 | 128 |

The ten edits were made to a copy that is a repository of its own, not to
the owner's tree. A second workspace followed that copy.

- **An unchanged tree** takes 0.05 to 0.15 s for the three smaller trees.
  spyder has 45,383 files with its submodules, and takes about 1.6 s of CPU
  and of wall time at a load average of 230. That misses the target of one
  second. No idle machine was available to try it on. The work left is two
  stats a file (the source and the workspace), git's listing of 15
  repositories, and reading and writing the records.
- **The first copy** is bound by creating files: 0.6 to 0.8 ms of CPU each,
  almost all of it in the kernel. `rsync -a` of the same jevons files used
  as much CPU (2.1 s) and took 4.4 s, against 6.1 s here a minute earlier.
  Wall time follows the disk queue: jevons took from 6 to 23 s in four runs.
- **Content held twice is fetched once.** sqlpipe has 68 MB of files and
  34 MB of distinct content.

## What it corrected in the design

| The design said | What is so |
|---|---|
| The largest working set is 91 MB, spyder's 2,287 files and 87 MB. | Those counts left out submodules. spyder is 45,383 files and 489 MB, and jago 24,432 files and 904 MB. |
| Hashing reuses cv's `(path, mtime, size)` cache. | That cache lives in one process, and each job is a process, so every job would hash everything. It also misses an edit that restores size and mtime, and would vouch for the wrong bytes. The snapshot's own cache is kept in a file and adds the inode and the change time, which no program can set back. |
| The Mac computes the difference from the manifest it last sent. | A leg can rewrite or delete a source file. The workspace compares the snapshot with its files, and asks for what differs. |
| The runner asks for blobs by hash. | One request a file would be 44,205 for spyder. `Blobs.Fetch` takes the whole list, so one response can carry it. |
| Blobs are read from the live tree during dispatch. | A requested blob with different bytes fails with `ErrBlobMismatch` and names the file. Fetching changes only private staging. Content already available by hash can satisfy the snapshot without reading the current source again. |
| `id_*` is a credential name. | The filename rule uses the names ssh writes, exactly: `id_rsa`, `id_dsa`, `id_ecdsa`, `id_ed25519`, `id_ecdsa_sk` and `id_ed25519_sk`. Other names are judged by content. Checked box2d's `id_pool.c` and `id_pool.h` in yourworld2 and yourworld2-iap, and both jago fixtures `id_corners_reviewer` and `id_hidden_reviewer`. Their files are present in snapshots. The yourworld2-playlisting checkout has no box2d files to include. |
| (nothing) | `*.pem`, `*.key`, `*.p12` and `*.pfx` withhold 735 files in spyder. A grant would have to release any that a build there reads. |
| (nothing) | Nested repositories outside the submodule list and absent submodules are reported and withheld. This also applies when the outer tree is standalone. |
| (nothing) | Snapshot paths use actual directory-entry spelling. Sync checks case and Unicode aliases on the destination filesystem and refuses names it cannot represent before installation. |
| (nothing) | If git fails, the snapshot fails. Listing every file instead would send the ignored ones. |

## Limits

- The files are not read at one instant. Each entry is exact, but an edit to
  two files during the pass can be half in the snapshot.
- A file that never stops changing fails the snapshot, by name.
- An unowned file, directory or symlink in the way of an install fails the
  sync. The record tracks prior ownership and uses a hard-link identity
  witness to recover each new file that made it through installation.
- The workspace and its external record are bound to the original
  directories. Existing prototype records without those identities
  require a new workspace. The existing directory and record can be kept.
- The filter withholds known credential names, files that start with a
  private-key header line (PEM, PGP, SSH2, PuTTY), and PEM bundles and JSON
  documents that hold one anywhere. Other files can contain secrets: a key
  quoted in source, in YAML or after a text preamble is sent.
