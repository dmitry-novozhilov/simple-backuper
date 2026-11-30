package app

import (
	"cmp"
	"slices"
	"sync"
	"time"
)

// ProgressReader is the pull interface to a command's live progress. Give a
// new zero-valued reader to Env.Progress and call Snapshot from a UI timer
// (e.g. every 250 ms). Sampling starts no goroutines and calls no UI code.
// Don't copy a reader after first use.
type ProgressReader struct {
	mu      sync.Mutex
	prog    *progress
	sampler progressSampler
	final   *screen
}

func (r *ProgressReader) attach(p *progress) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prog, r.sampler, r.final = p, progressSampler{}, nil
}

// Capture the last frame, without retaining the live command or its storage
// backend. stop can be called both explicitly and in a defer.
func (r *ProgressReader) finish(p *progress) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prog != nil && r.prog == p {
		last := r.sampler.read(p, time.Now())
		r.prog, r.sampler, r.final = nil, progressSampler{}, &last
	}
}

// Snapshot samples the model, returning false until the command has attached
// it. Once the display stops, the last sample remains available; the command's
// return value, not its percentage, tells whether it succeeded. Concurrent
// polls are safe. All returned data belongs to the caller.
func (r *ProgressReader) Snapshot() (ProgressSnapshot, bool) {
	r.mu.Lock()
	s := r.final
	if r.prog != nil {
		frame := r.sampler.read(r.prog, time.Now())
		s = &frame
	}
	r.mu.Unlock()
	if s == nil {
		return ProgressSnapshot{}, false
	}
	return s.snapshot(), true
}

// ProgressSnapshot describes a command without rendering anything. Phase,
// when nonempty, takes precedence over Stage. Counts describe the current or
// most recent measured stage, not necessarily the whole command. A backup's
// walk totals are provisional until its scan finishes. Fraction is in [0,1];
// use FractionKnown for a determinate bar. ETA and Rate refer to the active
// stage only. Rate is in RateUnit per second (zero if idle or not yet known).
type ProgressSnapshot struct {
	At, Started                       time.Time
	Title, From, To                   string
	Phase, Stage, Unit, Current       string
	Items, ItemsTotal                 int64
	Bytes, BytesTotal                 int64
	Fraction, Rate                    float64
	RateUnit                          string
	ETA                               time.Duration
	FractionKnown, ETAKnown, Stopping bool
	Counters                          []ProgressCounter
	Events                            []ProgressEvent // bounded recent history, oldest first
	Backup                            *BackupProgress // nil for all other tasks
}

// ProgressCounter is a named figure. An Alarm figure is a warning when nonzero.
type ProgressCounter struct {
	Name  string
	Value int64
	Alarm bool
}

// ProgressEvent is an event from the command's progress model. Kind is info,
// error, stored, version, skipped, upkeep or deleted. Path is empty for
// messages not associated with an item.
type ProgressEvent struct {
	At               time.Time
	Kind, Path, Text string
}

// BackupProgress adds the details of the walk, storage and current file.
type BackupProgress struct {
	Number                         int64
	Name                           string
	Resumed, ScanDone              bool
	ScannedPaths, ScannedBytes     int64
	File                           string // empty between files
	FileRead, FileSize             int64
	FileMap                        []FileCell // equal stretches of File, in order
	PlainNew, StoredNew, PlainOld  int64
	PlainAsIs, StoredAsIs          int64
	SpaceUsed, SpaceLimit          int64
	DeletedVersions                int
	DeletedBytes                   int64
	Checkpoints                    int
	LastCheckpoint, NextCheckpoint time.Time
	CheckpointSize                 int64
	Uploads                        UploadProgress
	Extensions                     []ExtensionProgress // most new plaintext first
	Upkeep                         *UpkeepProgress     // nil outside maintenance
}

// FileCell counts the bytes of a stretch of the current file in each state.
type FileCell struct {
	Packing, Queued, Uploading, Uploaded, Reused, Failed int64
}

// ExtensionProgress is compression of new data by extension. AsIs is the
// subset of Plain stored without trying to compress.
type ExtensionProgress struct {
	Extension           string
	Files               int
	Plain, Stored, AsIs int64
}

// UploadProgress measures uploads in flight. Max and Budget are the limits
// in objects and bytes. Sent (bytes) and Rate (bytes/s) are available only
// for backends that count traffic. Busy is recent mean fullness in [0,1].
type UploadProgress struct {
	Known, CountsSent               bool
	Parts, Max, Bytes, Budget, Sent int64
	Rate, Busy                      float64
	Waiting, Earlier                int64 // waiting versions; in-flight objects of earlier files
}

// UpkeepProgress counts work in one maintenance stage, not the whole backlog.
type UpkeepProgress struct {
	Stage, Stages, Done, Total int
	Unit                       string
	Deadline                   time.Time
}

var eventNames = [...]string{
	evInfo: "info", evError: "error", evStored: "stored", evVersion: "version",
	evSkipped: "skipped", evUpkeep: "upkeep", evDeleted: "deleted", evUnchanged: "unchanged",
}

func (s *screen) snapshot() ProgressSnapshot {
	p := ProgressSnapshot{At: s.now, Phase: s.phase, Stopping: s.stopping}
	for _, e := range s.events {
		p.Events = append(p.Events, ProgressEvent{At: e.at, Kind: eventNames[e.kind], Path: e.path, Text: e.text})
	}
	if t := s.task; t != nil {
		p.Title, p.From, p.To, p.Started = t.title, t.from, t.to, t.started
		p.Stage, p.Unit = t.stage, t.unit
		p.Items, p.ItemsTotal, p.Bytes, p.BytesTotal = t.items, t.itemsTotal, t.bytes, t.bytesTotal
		for _, f := range t.figures {
			p.Counters = append(p.Counters, ProgressCounter{f.name, f.n, f.alarm})
		}
		if s.phaseBytes {
			s.uploadSnapshot(&p)
		} else if p.Phase == "" {
			if t.unit == "" {
				p.Phase = "starting"
			} else {
				p.Current, p.Fraction, p.Rate = t.current, t.fraction(), s.rate
				p.RateUnit, p.FractionKnown = t.unit, t.itemsTotal > 0
				if t.usesBytes() {
					p.RateUnit, p.FractionKnown = "bytes", t.bytesTotal > 0
				}
				p.ETA, p.ETAKnown = t.eta()
			}
		}
		return p
	}

	v, u := &s.v, &s.up
	p.Title, p.To, p.Started = "backup", v.storage, v.started
	p.Unit, p.Items, p.ItemsTotal = "paths", v.items, max(s.scan.items, v.items)
	p.Bytes, p.BytesTotal = s.work()
	p.Backup = &BackupProgress{
		Number: v.n, Name: v.name, Resumed: v.resumed, ScanDone: s.scan.done,
		ScannedPaths: s.scan.items, ScannedBytes: s.scan.bytes, File: v.file,
		PlainNew: v.plainNew, StoredNew: v.storedNew, PlainOld: v.plainOld,
		PlainAsIs: v.plainAsIs, StoredAsIs: v.storedAsIs,
		SpaceUsed: v.spaceUsed, SpaceLimit: v.spaceLimit, DeletedVersions: v.deletedVersions, DeletedBytes: v.deletedBytes,
		Checkpoints: v.checkpoints, LastCheckpoint: v.lastCheckpoint, NextCheckpoint: v.nextCheckpoint, CheckpointSize: v.checkpointSize,
		Uploads: UploadProgress{
			Known: u.known, CountsSent: u.counts, Parts: u.parts, Max: int64(u.max), Bytes: u.bytes, Budget: u.budget,
			Sent: u.sent, Rate: s.upRate, Busy: s.upBusy, Waiting: int64(v.upWaiting), Earlier: min(int64(v.upEarlier), u.parts),
		},
		Extensions: extensionRows(v.exts),
	}
	if v.file != "" {
		b := p.Backup
		b.FileRead, b.FileSize = v.fileRead, v.fileSize
		b.FileMap = make([]FileCell, len(v.fileMap))
		for i, c := range v.fileMap {
			b.FileMap[i] = FileCell{c[mapPacking], c[mapQueued], c[mapUploading], c[mapUploaded], c[mapOld], c[mapFailed]}
		}
	}
	st := &v.stats
	p.Counters = []ProgressCounter{
		{"files", int64(st.files), false}, {"directories", int64(st.dirs), false}, {"symlinks", int64(st.links), false},
		{"unchanged", int64(st.unchanged), false}, {"new versions", int64(st.added), false}, {"resumed", int64(st.resumed), false},
		{"failed", int64(st.failed), true}, {"skipped", int64(st.skipped), false},
		{"new parts", int64(st.newParts), false}, {"reused parts", int64(st.reusedParts), false}, {"splits", int64(st.splits), false},
	}
	if !v.walkStarted.IsZero() {
		p.Stage = "walking"
	}
	if s.phaseBytes {
		s.uploadSnapshot(&p)
	} else if k := s.upkeep; !k.deadline.IsZero() {
		p.Backup.Upkeep = &UpkeepProgress{k.stage, k.stages, k.done, k.total, k.unit, k.deadline}
		p.Stage, p.Unit, p.Items, p.ItemsTotal = "upkeep", k.unit, int64(k.done), int64(k.total)
		p.Bytes, p.BytesTotal = 0, 0
		p.Fraction, p.FractionKnown = k.fraction(), k.unit != "" && k.total > 0
	} else if s.phaseTotal > 0 {
		p.Items, p.ItemsTotal = int64(s.phaseDone), int64(s.phaseTotal)
		p.Bytes, p.BytesTotal = 0, 0
		p.Fraction, p.FractionKnown = float64(s.phaseDone)/float64(s.phaseTotal), true
	} else if p.Phase == "" {
		if p.Stage == "" {
			p.Phase = "starting"
		} else {
			p.Current = cmp.Or(v.file, v.path)
			p.Fraction, p.FractionKnown = s.fraction(), s.scan.done
			p.Rate, p.RateUnit = s.rate, "bytes"
			p.ETA, p.ETAKnown = s.eta()
		}
	}
	return p
}

func extensionRows(stats map[string]extStat) []ExtensionProgress {
	var rows []ExtensionProgress
	for ext, e := range stats {
		if e.plain > 0 {
			rows = append(rows, ExtensionProgress{ext, e.files, e.plain, e.stored, e.asIs})
		}
	}
	slices.SortFunc(rows, func(a, b ExtensionProgress) int {
		return cmp.Or(cmp.Compare(b.Plain, a.Plain), cmp.Compare(a.Extension, b.Extension))
	})
	return rows
}

func (s *screen) uploadSnapshot(p *ProgressSnapshot) {
	p.Items, p.ItemsTotal, p.Unit = 0, 0, ""
	p.Bytes, p.BytesTotal = s.phaseDone, s.phaseTotal
	if s.phaseTotal > 0 {
		p.FractionKnown = true
		p.Fraction = float64(s.phaseDone) / float64(s.phaseTotal)
	}
}
