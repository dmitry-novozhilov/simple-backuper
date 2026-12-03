# Simple Backuper

**Quick starts:** [Русский](QUICKSTART.ru.md) · [Español](QUICKSTART.es.md)

A small backup tool for Linux hosts. It encrypts your files, deduplicates them and keeps them in an S3-compatible bucket or in a directory, with as many versions of every file as the space allows, most valuable first. One static binary, one config file, a handful of commands.

This is the third generation of the tool, a rewrite in Go. The Perl version that lived in this repository before (`App::SimpleBackuper` on CPAN) used a different storage format and is not compatible with this one; see [Coming from the Perl version](#coming-from-the-perl-version).

## What it does

- **Encryption before upload.** Every file is cut into frames, each frame is compressed with zstd and encrypted with AES-256-GCM under a random per-part key.
- **Compression chosen from the data.** What does not compress, such as video, photos and archives, is stored as is without trying; the rest is compressed at the strongest level. The backups learn which is which by the extension of the files and their first bytes, from what compressing them saved before, so there is nothing to configure. The storage holds ciphertext, keyed hashes and encrypted names. Nothing in the storage reads the content.
- **Every core at work.** The next files are read ahead and their new frames compressed on one goroutine per core while the walk records what is ready. Each such goroutine holds some 50 MB while it compresses; `GOMAXPROCS=2 simple-backuper backup` keeps it to two.
- **Small files in packs.** Parts under 1 MB go up in packs of 8 MB rather than one object each: a home directory of half a million small files becomes a few thousand objects, which the server stores, lists and returns far faster. A pack is a run of whole parts, so deduplication and deletion work as before.
- **Upkeep at the end of each backup.** Within the larger of 15 minutes and a quarter of the time the backup took, a backup deletes the versions of paths the config has left out for over a week, compacts packs that deletions left a quarter empty, moves older small parts into packs, and compresses again, from the files on disk, what older versions stored with less compression. What does not fit in the time is done by the next backups.
- **The password is the only key.** All the keys are derived from one password. The host that makes backups keeps a public key and a host key: it can write backups and see its own file names, but it cannot read what it uploaded. Restoring needs the password and nothing else, so a lost host is no loss.
- **Deduplication across files and versions.** Frames are cut by content, so an insert in the middle of a file shifts nothing: unchanged frames are found by their hash and reused. A change inside a large file re-uploads only the changed frames. A part in the storage is split in place when a new version shares only a piece of it, without downloading or re-uploading anything.
- **Versions by priority.** Every path has a priority from the config. If a new part would exceed the storage limit, eligible versions from past backups are removed starting with the lowest priority. For a given priority, larger stored size and more backups since the version was last seen give it more weight for eviction. Priorities follow the current config: a path you exclude keeps the versions already stored for a week, the first to go if space runs out, and then they are deleted. Putting it back in the config within the week keeps them.
- **The database lives in the storage.** The host downloads it for the duration of a run, verifies its signature and uploads it back. There is nothing to keep on the host except the config.
- **Blind replication.** A replica of any size takes the most valuable whole groups of parts that fit, with no keys at all. It is a complete storage to restore from.

The design is written up in [spec.md](spec.md) (in Russian).

### What happens when storage fills up?

![Three files with different priorities and two saved versions each. The oldest version of the lowest-priority file is removed. Its unique part H makes room for J, while shared part G and all higher-priority versions stay.](docs/diagrams/priority-eviction.gif)

In this example, a third version of `project.tar` reuses part A and needs room for just one new part, J. Simple Backuper removes `cache.bin` v1 first: it has the lowest priority and is the older of two equally sized versions. That frees H, its only unique part. G stays because `cache.bin` v2 still references it. Once J fits, eviction stops: `project.tar` has three versions and `photos.tar` still has both of its versions.

Eviction selects **whole file versions** and frees only parts no remaining version needs. For packed parts, unused bytes inside a pack that still holds live parts are reclaimed when the pack is compacted.

## Installing

With Go 1.21 or newer, which downloads the toolchain the module asks for:

```
go install github.com/dmitry-novozhilov/simple-backuper@latest
```

Or from a clone, with `make`:

```
git clone https://github.com/dmitry-novozhilov/simple-backuper.git
cd simple-backuper
make test build
make install
```

`make install` puts the binaries into the first writable directory of your `PATH`, such as `~/.local/bin`, and says where. `make install BINDIR=<dir>` chooses the directory. The CLI, `simple-backuper`, is static and has no runtime dependencies. `simple-backuper version` tells which build it is.

### Release tags

`make next-version` prints the next tag without changing the repository. It increments the patch of the highest local `vX.Y.Z` tag by default; use `BUMP=minor`, `BUMP=major`, or `TAG=vX.Y.Z` to specify a tag explicitly. Fetch tags from `origin` before calculating a release.

`make release` uses the same calculation, requires a clean `master` branch, and asks before creating an annotated tag and pushing the branch and tag to `origin`. Use `YES=1` to skip the prompt. The tag push starts the [Release workflow](https://github.com/dmitry-novozhilov/simple-backuper/actions/workflows/release.yml): it runs the tests and publishes a [GitHub Release](https://github.com/dmitry-novozhilov/simple-backuper/releases) with Linux x86_64 CLI and GUI archives and SHA-256 checksums. Notes come from commit subjects unless `docs/releases/<tag>.md` exists.

If the tag is already on GitHub but no release was published, open **Actions → Release → Run workflow** on `master` and enter the existing tag in `release_tag`. The workflow tests and builds that tag, not the tip of `master`. Leave the field empty to build without publishing. When setting up the workflow in a new repository, push it to the default branch before pushing the first release tag.

If a failed release needs a fix on a newer commit, commit the fix and run `make rerelease` on a clean `master`. It moves the highest local release tag (or `TAG=vX.Y.Z`) to the current commit and pushes it, provided the old tag on `origin` matches. It asks for confirmation unless `YES=1` is set. Only move a tag that has not been distributed: published Git tags and Go module versions should stay immutable.

### Optional desktop GUI (Linux)

The desktop application is a separate binary. To build it, install a C++17 compiler, `pkg-config` and the Qt 6 Widgets development files (on Debian/Ubuntu: `g++ pkg-config qt6-base-dev`).

When `pkg-config` finds Qt 6 Widgets, `make install` installs `simple-backuper-gui` alongside the CLI and adds **Simple Backuper** to the **System** section of the application menu. Use `make install-gui` to require the GUI or `make install WITH_GUI=0` for a CLI-only install. The menu entry goes to `${XDG_DATA_HOME:-$HOME/.local/share}/applications` for a user install or `/usr/local/share/applications` when run as root. Use `DESKTOPDIR=<dir>` to override this. `make uninstall` removes both binaries and the menu entry; pass the same `BINDIR` and `DESKTOPDIR` if you set them at install time.

To build and run the GUI without installing it:

```sh
make gui
./simple-backuper-gui                         # uses ~/.simple-backuper/config
./simple-backuper-gui --config /path/to/config
```

Use the task sidebar (a dropdown in narrow windows) to open **Rules**, **Archive files**, **Restore**, **Verification**, or **Statistics**. Task navigation is hidden while an operation is running. **Overview** reads the local configuration without contacting storage. It separates preparing a new backup from opening the previous backup report in the current session. On first launch, choose whether to connect to an existing archive or create new storage.

In **Archive files**, choose a backup or the latest version of each file, then navigate the folder tree. **Restore selected version** fills in the archive path and backup; it does not run the restore. Enter the final destination path to preview the changes. Writing to disk requires a separate confirmation, and passwords are always requested in masked dialogs.

Long-running operations show the current phase, progress and recent events. Backup shows space usage, counters, the current file map and compression on the same screen as progress and the event log. **Pause** requests a pause at safe points; **Stop** requests cancellation. Closing the window waits for the command to finish cleanup. Use the task navigation to switch screens after the operation; **View last result** opens the report without running the task again. Use **Diagnostic text** to inspect or copy the command messages.

**Statistics** has two tabs: **Storage history** is a heat map with a linear age axis in days and priorities on the vertical axis. Each day gets its own column when it fits; otherwise only days that share a pixel are grouped. Color encodes the retained file-path count on a shared scale; hover over a cell for the exact count. Each path is counted once, using the age of its oldest retained regular-file version. **Compression** shows the extension summary and detailed measurements for the newest retained versions. Both reports are prepared after each completed backup and saved in an encrypted local cache next to the configuration. They open without contacting storage, even after restarting the app. If there is no cache, opening **Statistics** prepares the reports from the latest completed backup. Compression requires the host keys; history alone is also available without them via `stats --storage`.

`make test-gui` runs the GUI tests using Qt’s offscreen platform. The normal `make build` and `make test` targets do not build the GUI or need Qt; the CLI still builds with `CGO_ENABLED=0`.

#### Desktop screenshots

Shown in Russian. Click a screenshot to view it at full size.

| Priority rules | Backup progress |
| --- | --- |
| [![Priority rules editor showing the rule that applies to a selected path](docs/screenshots/backup-contents-1180x760.png)](docs/screenshots/backup-contents-1180x760.png) | [![Live backup progress with storage usage, file progress, and recent events](docs/screenshots/backup-progress-1180x760.png)](docs/screenshots/backup-progress-1180x760.png) |

| Archive browser | Storage history |
| --- | --- |
| [![Archive browser with a selected file version ready to restore](docs/screenshots/archive-files-1180x760.png)](docs/screenshots/archive-files-1180x760.png) | [![Storage history heatmap showing retained file counts by age and priority](docs/screenshots/storage-history-1180x760.png)](docs/screenshots/storage-history-1180x760.png) |

See the [full Qt screenshot gallery](docs/screenshots/README.md) for more screens and the compact layout, or the [v3 roadmap](docs/ROADMAP.ru.md).

## Configuring

The config is JSON with comments and trailing commas, by default at `~/.simple-backuper/config`. Every command takes `--config <path>` to use another one. The directory of the config also holds the local copy of the database and a lock file.

```javascript
{
    // Where the backups go: an S3 bucket with a prefix, or a directory.
    "storage":     "s3://my-bucket/backups/laptop",   // or "/mnt/backups", "~/backups"

    // How to reach the S3 service. Every field is optional: the credentials default to
    // AWS_ACCESS_KEY_ID and AWS_SECRET_ACCESS_KEY, the endpoint to AWS_ENDPOINT_URL, then s3.amazonaws.com.
    "s3": {
        "endpoint":   "s3.eu-central-003.backblazeb2.com",
        "region":     "",
        "access_key": "...",
        "secret_key": "...",
        "insecure":   false,     // plain HTTP, for local test servers
    },

    // The most the storage may hold. When reached, the least valuable versions are deleted
    // before each upload. K, M, G and T are powers of 1000. No field, or empty: no limit.
    "space_limit": "100G",

    // How many new parts go up at once, 8 if absent. Each request to a remote server waits
    // for the network; several at a time hide that, at up to 256 MB of memory in flight.
    "uploads": 8,

    // What to back up: paths or globs with priorities. A path takes the priority of the longest
    // rule matching it or one of its parents. 0 excludes, and what was stored goes a week later;
    // the higher the priority, the later its versions are deleted when space runs out.
    "files": {
        "~":                          5,
        "~/.gnupg":                   50,
        "~/.ssh":                     50,
        "~/.cache":                   0,
        "~/.local/share/Trash":       0,
        "~/.mozilla/firefox/*/Cache": 0,
    },

    // Optional: where replicate copies to. "s3" defaults to the section above.
    "replica": { "storage": "s3://other-bucket/laptop", "space_limit": "50G" },
}
```

`init` and `connect` add three more fields, `enc_pub`, `sign_seed` and `hk`, and make the file readable by its owner only. Keep the rest of the file as you like: they edit it in place without touching your comments.

In `files`, use absolute paths or paths starting with `~/`. A single `*` stays within one path component. As a whole component, `**` matches zero or more components: `~/a/**/myfile` matches `~/a/myfile`, `~/a/b/myfile`, and `~/a/b/c/myfile`. Recursive expansion does not follow directory symlinks. If you previously used `**` to mean a single level, replace it with `*`.

To change backup priorities interactively, run `simple-backuper configure` or open **configure** in the desktop GUI. Unlike **files**, which browses an archive, this editor browses the local filesystem. Each row shows the effective priority, including rules inherited from a parent or matched by a glob. Saving a priority applies to the selected path (and its descendants unless a more specific rule wins); **0** excludes it. Changes go straight into the selected config, preserving comments. In the desktop editor, click a path on the left to select its governing rule on the right. Double-click a path to add a literal rule, or choose **+ Pattern** and type a glob. To change an existing pattern or priority, double-click its rule or select it and choose **Edit rule**, then **Save rule**. To remove a selected rule, choose **Delete rule** and confirm; matching paths fall back to the remaining rules. Select a rule to highlight its effective matches in the expanded tree; the status bar counts matching regular files and bytes on disk, including unopened folders. No storage connection or password is needed.

## Commands

```
simple-backuper init                                                 create a storage for this config
simple-backuper connect                                              join this host to an existing storage
simple-backuper backup [--name <name>] [--verbose] [--tui]           make a backup
simple-backuper restore --path <path> --to <path> [--backup <name|N>] [--write] [--verbose]
simple-backuper configure                                            edit local file priorities
simple-backuper files [--backup <name|N>]                            interactive archive browser
simple-backuper ls [<path>] [--backup <name|N>]                      what the backups hold
simple-backuper stats                                                how the files compress, by extension
simple-backuper stats --storage [--tui]                              how far file history goes back, by priority
simple-backuper check [--deep|--decrypt] [--sample <percent>] [--disk [--backup <name|N>]]
simple-backuper replicate [--to <storage>] [--limit <size>]          copy the most valuable groups elsewhere
simple-backuper rekey                                                change the password
```

Every command takes `--config <path>`. Passwords are asked on the terminal without echo, or read as a line from stdin when it is not a terminal.

## First backup

1. Write the config.
2. `simple-backuper init` asks for a password twice. It creates the bucket if there is none and the key may do so. Choose a long one: the keys are derived from it, and anyone with the storage can try passwords offline at the cost of a second and a gigabyte of memory each. There is no recovery without it.
3. `simple-backuper backup --name initial --verbose` shows every file as it goes. The first backup uploads everything and takes a while; the next ones upload what changed.

## Scheduled backups

```
0 3 * * * simple-backuper backup >> ~/.simple-backuper/backup.log 2>&1
```

A backup without `--name` is named by its start time. The command prints a summary at the end, reports every file it could not read, and exits with status 1 if there were any. It takes a lock in the storage, so two hosts cannot write one storage at a time; a lock older than a day is taken as a leftover of a crash, and one left by a crashed run of the same host and config is taken over at once.

## Progress and interruptions

On a terminal, `backup` keeps a status line on stderr: a bar of the share done with the bytes, speed, time left and the current file written over it. The time left is priced from the whole run, per file and per byte of the files read so far, so a directory of small files does not make it jump. `--tui` shows a full screen instead, its bars as wide as the screen with their figures written over them: the progress and the time left, new data against data already in the storage, the compression achieved overall and by file extension, with whether the extension was compressed or stored as is, the space used, how full the uploads have been lately and how fast they go, which tells whether the network or the reading holds the backup back, a map of the file being read showing which of its bytes were found in the storage and where the new ones are on their way (compressing, waiting to upload, uploading, uploaded), and the latest events. Press `f` to cycle the recent-event status filter. A file is reported as stored once all its parts have been uploaded and its version is in the database. `q` on that screen stops the backup. Without a terminal, as under cron, there is neither.

Replication is a server-side CLI operation; it has no GUI or full-screen mode.

During backup, restore, or check, press `p` in the TUI or click **Pause** in the GUI. Press `p` again or click **Resume** to continue the same run. Pause is cooperative: workers wait between files, frames, or other units of work. An upload, database operation, or other work already underway can finish; the progress display remains live. Pause does not save a checkpoint or release locks. For a long break, use **Stop** or `q` instead: stopping still works while paused and uses the normal backup interruption and recovery path.

The time left counts the files expected to be read: those whose status changed since the previous backup started. A first backup expects to read everything.

`Walk ETA` estimates the file walk only. After the walk, the display switches to the work actually in progress. During upkeep it shows the stage, how many of its candidates have been handled, and the time left in the shared upkeep budget (15 minutes or a quarter of the time already spent, whichever is greater). Upkeep may finish early. When the budget expires, work already in progress can still finish; saving the final database is a separate phase.

New parts go up in the background, `uploads` of them at a time, while the backup reads on. A version of a file is recorded once all its parts have landed, so a saved database never lists an object that is not there.

A long backup saves its database to the storage as it goes, every ten minutes or so, and once more when it is interrupted with Ctrl-C or `q` or stops on an error. The next `backup` continues it where it stopped instead of starting over: files already done are skipped, and parts uploaded for a file that was cut in the middle are reused when the file is read again. The database saved on the way out also stays on the host as the local copy, so the next run does not download it again. A second Ctrl-C quits at once, losing only what was done since the last save. Until it is finished, `restore` and `ls` take the previous finished backup by default.

A request the storage fails, with no answer within a minute or an error such as 503, is sent again, up to ten attempts in all; every failed attempt is printed, and while the database goes up the status line shows the last one. When the database cannot be uploaded at all, whether on a save or at the end, it stays on the host in the directory of the config, and the next `backup` there continues from it: nothing uploaded since the last save that went through is lost. A save that failed is not tried again on the way out.

## Looking around

`simple-backuper ls` lists the backups and the top level. `simple-backuper ls /home/me` shows the versions of a path and its entries with their modes, owners, sizes, mtimes and the range of backups holding them. `--backup` narrows it to what one backup held.

`simple-backuper stats` shows, by extension, how the newest versions of the files compress: their number, their size, what their parts take in the storage and the ratio, then how much of the extension the backups have measured and what they do with it, compress at best or store as is, and the same for the first bytes of the files.

`simple-backuper stats --storage` answers a different question: **how old is the oldest file version I still have?** Each path with a retained regular-file version counts once, at the priority recorded in the database. Age is the time since the start of the first backup holding its oldest remaining regular-file version, not the file's modification time. This includes files gone from disk, excluded files (priority 0) until their versions are removed, and versions already saved by an unfinished backup. The report reads the database, not the file objects: on a partial replica use `check` to find missing parts. No host keys or password are needed.

In the overview, read **across** a priority to see file counts from youngest to oldest, or **down** an age column to compare priorities. The small charts on the right share one scale; the `all` row gives the totals. Below, each priority has a bar chart scaled to its own busiest age interval. For example, 12 in the `7-29d` column means 12 paths whose oldest retained version goes back at least 7 but less than 30 days. With `--tui` and terminal input, use `j/k` to scroll, space/`b` to page, `h/l` to pan, and `q` to close. The plain report can also be piped or saved.

`simple-backuper check` compares the storage with the database and reports stray objects, lost parts and the versions they make incomplete. `--deep` reads every part and checks it against the database. It needs no keys, so it also works for a replica from any machine. It repairs nothing: the next backup cleans stray objects among the parts and drops the versions whose parts are gone.

On the original host, `simple-backuper check --disk` also compares the paths selected by the current `files` rules with the newest finished backup. Use `--backup <name|N>` to select another finished backup. It reports missing, new and changed paths, including differences in type, permissions, owner, group, modification time and symlink target. Regular files of the same size are read even if their modification time matches. Differences make the command exit with status 1; ordinary edits since the backup also count as differences, so run it against a quiet source tree.

The report shows the recorded start and finish of the backup and groups differences as **likely changes during backup**, **likely changes after backup**, or **unclear timing**. For a changed path it uses the disk's modification time if it differs from the saved one; for a path found only on disk it uses the inode creation time (`btime`), when available. A `ctime` inside or after the window is only a hint, not enough to move a path out of the unclear group. Paths missing from disk also have unclear timing. Times in the start or finish second, or in the future, do not count as evidence. A backup walks a live tree: these timestamps do not tell when a file was read or its directory listed. All three groups still cause exit status 1.

`--disk` uses the host key in the config and does not download part or pack bodies. It can be combined with `--deep` to verify those bodies or with `--decrypt` to verify them by the password. With `--decrypt`, the password also supplies the host key, so only the storage and `files` rules need to be configured.

## Recovering

On any machine with the storage reachable:

1. Write a config with `storage` and, for S3, the `s3` section. Nothing else is needed: no keys, no database.
2. `simple-backuper restore --path /home/me/Documents --to /tmp/documents` asks for the password and reports what it would do. `--backup` picks a backup by name or number, the newest by default.
3. The same command with `--write` does it.

`--to` is what the restored path becomes, as with `cp`: the entries of a directory land directly in it. The default backup is the newest finished one. Files already there with the right content are left alone, so restoring over a damaged tree downloads only what differs. Owners are set only when running as root; modes and mtimes always.

To keep making backups from the new machine, run `simple-backuper connect` with the password: it writes the keys into the config.

## Replication

```
simple-backuper replicate --to s3://other-bucket/laptop --limit 50G
```

or, with the `replica` section in the config, just `simple-backuper replicate`. The replica gets the most valuable groups of parts that fit, the database and the metadata. It is a storage like any other: `restore` works from it with the password, `check` shows which versions did not fit. Run it from the backup host after the backup, or from any other machine: it needs no keys.

## Changing the password

`simple-backuper rekey` asks for the current and the new password and re-seals every key in the storage. The content is not touched. Every other host using the storage must then remove `enc_pub`, `sign_seed` and `hk` from its config and run `connect` with the new password; until it does, its backups refuse to run, because its keys no longer match the storage.

## What is in the storage

```
meta           the parameters of the password derivation and the chunking, the signing key, the sealed host key; signed
lock           the host that is backing up right now and since when
db/<N>         the database after backup N, zstd-compressed SQLite with a signature; the three newest are kept
db/<N>.<s>.<k> the k-th delta on db/<N> while a backup runs, s naming db/<N> by its signature
parts/ab/<id>  the parts: sequences of encrypted frames, named by the hash of their ciphertext; ab is the first byte of the id
parts/ab/<id>.pack  packs of parts under 1 MB, one after another
```

The parts are spread over 256 prefixes because servers that keep an object as a directory on a file system, RustFS and MinIO among them, are bound by the file system's limit of subdirectories in one directory: ext4 without `dir_nlink` stops at 65000, and each backed up file makes at least one part.

The database structure is open: a replicator or an auditor sees a tree without names, sizes, times, keyed hashes and sealed keys. Names, symlink targets and owner names are encrypted; the hashes are keyed, so the storage cannot check whether content known to it is there.

## S3 servers

Any S3-compatible server should do. What is used: SigV4 with path-style addressing, unsigned payloads, `PutObject` and multipart uploads, `GetObject` with ranges, `HeadObject`, `DeleteObject`, `ListObjectsV2`, `GetBucketLocation` when no region is configured. Splitting a part in place uses `UploadPartCopy` with a source range; a server that refuses it gets the split through the client, which downloads up to a part each time and says so once per run. The bucket must exist; leave versioning off, or deleted parts stay as old versions and the space limit means nothing.

Tested against:

- [Garage](https://garagehq.deuxfleurs.fr/) 2.5.0: everything on the server, except that Garage will not copy ranges of the objects under 3072 bytes it stores inline, which the client then does; a part that small and splittable takes highly compressible data.
- [RustFS](https://rustfs.com/) 1.0.5: everything on the server.
- [moto](https://github.com/getmoto/moto) as a stand-in for AWS S3.

`make test-s3` downloads the pinned Garage and RustFS releases into `~/.cache/simple-backuper-test`, starts each on a loopback port with a fresh data directory and runs the storage tests and a backup, restore, check and replicate cycle against it. Any other server: `go test ./storage ./app -run TestS3Env` with `SB_TEST_S3_ENDPOINT`, `SB_TEST_S3_BUCKET`, `SB_TEST_S3_ACCESS`, `SB_TEST_S3_SECRET`, optionally `SB_TEST_S3_REGION`, and `SB_TEST_S3_INSECURE=1` for plain HTTP; the tests use a fresh prefix of the bucket and empty it afterwards.

## Limits

- Linux only: it uses `flock` and the Unix stat fields.
- Storage is S3 or a directory, see [S3 servers](#s3-servers). SFTP, which the Perl version had, is not supported: splitting a part in place needs server-side range copies.
- Frames are at least 1 MiB, so deduplication does not see changes finer than that, and a new part is at most 64 MiB.
- The database is downloaded at the start of every run unless the local copy is current, and uploaded whole at the end. A million files make on the order of a hundred megabytes of it.
- Symlinks are stored as symlinks and never followed. Sockets, devices and FIFOs are skipped. Hard links are stored as separate files.

## Upgrading from an earlier build of this one

The first command with the keys rewrites the database to the current schema: parts are referred to by number, names are 12 bytes shorter, and the indexes and part ids no longer go into the dump. The first backup after that uploads it, and it can no longer be read by an earlier build. Parts written before keep a key of their own sealed per part, 80 bytes each in the database; `simple-backuper rekey`, which may be given the same password again, wraps them in 32 bytes. Other hosts of the storage then run `connect` again.

While a backup runs, its saves of progress upload only what changed, as deltas next to the last full dump; the end of each backup uploads the whole database and drops the deltas.

## Coming from the Perl version

The storage format, the database and the keys are new, so an old storage cannot be continued. Keep it for its history and start a new one with `init`; restore from the old one with the last Perl release, `App::SimpleBackuper` 0.2.26 from CPAN. The config is almost the same, apart from the keys: `public_key`, `db`, `compression_level` and `compression` are gone, `s3` is new, and SFTP storages have to move to S3 or a directory. A `compression` section left in the config is ignored with a warning.

## License

GPL-3.0, see [LICENSE](LICENSE).
