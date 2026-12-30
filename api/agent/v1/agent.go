// Package v1 is the API of the agent in the server runtime image: the HTTP
// API it serves next to the Minecraft server, and the one-shot Job mode of
// the same binary.
//
// # Trust
//
// The agent shares its Pod with plugin and mod code, so it treats everything
// in its Pod as untrusted: its API grants nothing that code could not
// already do, and everything it reports is display-only. The operator never
// trusts the agent for decisions (sleep, backup checksums).
//
// # Authentication
//
// Every request except PathHealthz and PathReadyz must carry
// "Authorization: Bearer <token>", where token is the content of the file
// named by $QUMINE_AGENT_TOKEN_FILE (runtime/v1 AgentTokenPath), trimmed of
// whitespace. Compare tokens in constant time. Requests without a valid
// token get 401.
//
// # Errors
//
// Errors are returned as an Error JSON body with a 4xx or 5xx status.
//
// # Endpoints
//
//	GET    /healthz             200 while the agent runs.
//	GET    /readyz              200 while the server accepts players (a Java
//	                            status ping or a valid Bedrock server card).
//	GET    /v1/status           Status, with the container's resources
//	                            and the in-game access changes.
//	POST   /v1/console          ConsoleRequest; 204 once written to the
//	                            server's console. 409 if the server is not
//	                            running, also right after it exited.
//	GET    /v1/logs             Console output as text/plain. ?tail=N (last
//	                            N lines, default 200, max 5000),
//	                            ?follow=true keeps streaming new lines.
//	                            A line over 8 KiB is cut at a UTF-8
//	                            boundary to at most 8 KiB, and the rest
//	                            dropped.
//	POST   /v1/backups          BackupRequest; 202 with a BackupOperation.
//	                            Idempotent per ID. 409 while another backup
//	                            runs or the server is not running.
//	GET    /v1/backups/{id}     BackupOperation; 404 if unknown (for example
//	                            after an agent restart).
//	POST   /v1/saves/pause      PauseRequest; 200 with a PauseResponse once
//	                            the world is flushed. Idempotent per ID. 400
//	                            for MaxSeconds outside 1 to MaxPauseSeconds
//	                            when no pause has this ID.
//	                            409 while a backup or another pause runs, the
//	                            server is not running, or the pause with
//	                            this ID ended other than by failing. 500
//	                            when the server did not pause (see Save
//	                            pauses), also for a repeat of that pause
//	                            until it is resumed.
//	POST   /v1/saves/resume     ResumeRequest; 200 with a ResumeResponse once
//	                            saving is back as it was before the pause.
//	                            500 if the request ends before then.
//	GET    /v1/files/{path}     A directory lists as []FileInfo
//	                            (application/json), with Managed set on the
//	                            files the runtime manages (from its state;
//	                            none when that can't be read); a file
//	                            returns its bytes,
//	                            with an ETag for a file of at most
//	                            MaxHashedFile bytes (see File versions).
//	                            409 for a FIFO or another special file.
//	                            ?archive=zip streams a directory or a file
//	                            as a zip (see Folder downloads).
//	PUT    /v1/files/{path}     Writes the request body to a file, creating
//	                            parent directories; 204 with the ETag of
//	                            what it wrote (at most MaxHashedFile bytes).
//	                            ?ifMatch=<hex> or ?ifNoneMatch=* make the
//	                            write conditional (see File versions). 413
//	                            when the volume or its quota is full
//	                            (ENOSPC, EDQUOT).
//	DELETE /v1/files/{path}     Removes a file or an empty directory;
//	                            ?recursive=true removes a directory tree.
//	POST   /v1/files/{path}     ?op=mkdir creates the directory and its
//	                            parents; 409 when anything is at the path.
//	                            ?op=rename&to=<path> renames or moves path
//	                            to "to", creating its parents; a symbolic
//	                            link is renamed, not what it points to. 409
//	                            when anything is at "to" (never replaced)
//	                            or for a directory into itself, 404 when
//	                            path is missing. No body; 204 when done. 400
//	                            for another or no op, and for the data
//	                            directory itself.
//
// File paths are relative to the data directory. The agent resolves them
// inside it without following symbolic links out of it (os.Root), and
// rejects absolute paths and "..", also in a rename's "to". ".qumine"
// holds the agent's state: PUT, DELETE and POST at or under it get 403,
// also through symbolic links, and so does a rename to it. Under "run",
// PUT, DELETE and POST get 409 until the runtime, content and settings are
// in place. In every mode they get 409 while the volume holds an unfinished
// restore, which the next start clears.
//
// # File versions
//
// A file's version is the SHA-256 of its content, as 64 lowercase hex
// digits; its ETag is that, quoted. GET sets it for a regular file of at
// most MaxHashedFile bytes, and then honours If-None-Match and If-Range.
// A PUT with ?ifMatch=<hex> writes only if a regular file of at most
// MaxHashedFile bytes is at the path and has that version; with
// ?ifNoneMatch=* only if nothing (no file, directory or symbolic link) is
// at the path. Otherwise it gets 412 and nothing is written. The check
// and the write happen under the volume's write lock, so no other write
// of the file API comes between them. Both parameters on one request, an
// ifMatch that is not 64 lowercase hex digits or an ifNoneMatch other
// than "*" get 400.
//
// # Folder downloads
//
// GET ?archive=zip answers application/zip without a Content-Length,
// streamed with data descriptors. Entry names are relative to the path
// (a file's is its name); directories have entries of their own. The
// walk never follows symbolic links (they are left out), and leaves out
// special files, the temporary files of unfinished PUTs, and, for the
// data directory itself, ".qumine". Compressed formats (.jar, .zip, .gz,
// .mca, .mcr, .png, .jpg, .ogg, .zst, .xz) are stored, the rest deflated
// at the fastest level. One archive runs at a time; another gets 409. A
// client that goes away stops the walk. An error after the headers are
// sent can only cut the stream: the zip is then truncated. The archive of
// a running server's world can be inconsistent: saves are not paused.
//
// # Save pauses
//
// A pause runs "save-off", then "save-all flush", as a live backup does,
// so the volume can be captured from outside while the server runs. It
// holds the agent's one operation slot, which backups share, until saving
// is back as it was: after a resume, after MaxSeconds (the agent then
// resumes saving by itself), at a stop, or right after a pause that
// failed. Resuming runs "save-on" until the server confirms it. Saving
// that was off before the pause (AlreadyOff) stays off. A pause fails
// (500) when the server does not confirm save-off or the flush, refuses
// the flush, or has no save-all (Folia).
//
// # Job mode
//
// "qumine-agent job" reads a JobRequest from runtime/v1 JobDir +
// "/request.json", performs it against the data directory without starting
// the server, writes a JobResult as JSON to /dev/termination-log (at most
// 4096 bytes) and exits 0 on success, non-zero on failure. A non-zero exit
// may leave no result, also after the work succeeded: treat that as failed.
//
// "qumine-agent serve --no-server" serves the HTTP API on a volume without
// starting the server, so files can be managed while a server is stopped.
// It answers /readyz with 503 (no server), so probe it on /healthz.
//
// # Exit reasons
//
// When "qumine-agent run" exits because of a failure, it writes
// "<Reason>: <message>" to /dev/termination-log with one of the Reason
// constants, so the operator can report why a start failed or a running
// server stopped. "serve --no-server" writes no reason; it exits 1 if its
// API stops on its own.
package v1

import "time"

// HTTP paths.
const (
	PathHealthz = "/healthz"
	PathReadyz  = "/readyz"
	PathStatus  = "/v1/status"
	PathConsole = "/v1/console"
	PathLogs    = "/v1/logs"
	PathBackups = "/v1/backups"
	PathPause   = "/v1/saves/pause"
	PathResume  = "/v1/saves/resume"
	PathFiles   = "/v1/files/"
)

// MaxHashedFile bounds the files the agent versions: a regular file of at
// most this many bytes gets an ETag, and only such a file can match
// ?ifMatch.
const MaxHashedFile = 32 << 20

// JobRequestFile is the name of the JobRequest file in runtime/v1 JobDir.
const JobRequestFile = "request.json"

// Reasons the runtime writes to its termination log.
const (
	ReasonInvalidConfig         = "InvalidConfig"
	ReasonPrepareFailed         = "PrepareFailed"
	ReasonBootstrapFailed       = "BootstrapFailed"
	ReasonAddonDownloadFailed   = "AddonDownloadFailed"
	ReasonAddonChecksumMismatch = "AddonChecksumMismatch"
	// ReasonAddonConflict: an addon would overwrite a file that was
	// uploaded through the file manager.
	ReasonAddonConflict = "AddonConflict"
	// ReasonAddonIncompatible: a mod is not a jar, or was built only for
	// another loader.
	ReasonAddonIncompatible = "AddonIncompatible"
	// ReasonModpackDownloadFailed: the modpack or one of its files cannot
	// be fetched.
	ReasonModpackDownloadFailed = "ModpackDownloadFailed"
	// ReasonModpackChecksumMismatch: the modpack or one of its files does
	// not match its checksum.
	ReasonModpackChecksumMismatch = "ModpackChecksumMismatch"
	// ReasonBedrockPackFailed: a pack failed verification or couldn't be activated safely.
	ReasonBedrockPackFailed = "BedrockPackFailed"
	// ReasonModpackInvalid: a bad index, an unsafe path, a symbolic link,
	// a limit exceeded, or a file without a SHA-512.
	ReasonModpackInvalid = "ModpackInvalid"
	// ReasonModpackIncompatible: the modpack's game version or loader
	// differs from the server's software.
	ReasonModpackIncompatible = "ModpackIncompatible"
	// ReasonModpackConflict: a modpack path is owned by an addon, or is a
	// file the runtime did not install.
	ReasonModpackConflict = "ModpackConflict"
	// ReasonConfigFailed: a file of the server configuration's configs
	// cannot be set: a path not allowed, the runtime's own file, a symbolic
	// link, or a file that does not parse. The message names the path.
	ReasonConfigFailed = "ConfigFailed"
	// ReasonServerExited: the server process exited with a non-zero code.
	ReasonServerExited = "ServerExited"
	// ReasonAgentAPIFailed: the agent's HTTP API stopped on its own, so
	// the agent ended preparation or stopped the server it could no longer
	// manage.
	ReasonAgentAPIFailed = "AgentAPIFailed"
)

// FileInfo is one entry of a directory listing.
type FileInfo struct {
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	ModTime time.Time `json:"modTime"`
	Dir     bool      `json:"dir,omitempty"`
	Symlink bool      `json:"symlink,omitempty"`
	// Managed names what manages the file, if anything: "addon" for an
	// addon the runtime installed, "modpack" for a file of a modpack's
	// index. A hand edit of such a file fails the next start or is
	// replaced. The set of values is open.
	Managed string `json:"managed,omitempty"`
}

// Values of FileInfo.Managed.
const (
	ManagedAddon   = "addon"
	ManagedModpack = "modpack"
)

// Error is the body of an error response.
type Error struct {
	Message string `json:"message"`
}

// ServerState is the state of the Minecraft server process.
type ServerState string

const (
	// StateStarting: the process runs but does not accept players yet.
	StateStarting ServerState = "Starting"
	// StateRunning: the server accepts players.
	StateRunning ServerState = "Running"
	// StateStopping: the server is saving and shutting down.
	StateStopping ServerState = "Stopping"
	// StateStopped: no server process runs (agent-only mode, or it exited).
	StateStopped ServerState = "Stopped"
)

// Status is reported by GET /v1/status. Like everything the agent reports,
// it is for display only.
type Status struct {
	Voice   *VoiceStatus `json:"voice,omitempty"`
	State   ServerState  `json:"state"`
	Players Players      `json:"players"`
	// Live, optional measurements. Never infer zero from an absent sample.
	Ticks  *Ticks  `json:"ticks,omitempty"`
	Roster *Roster `json:"roster,omitempty"`
	// DataUsedBytes is the size of the data directory, refreshed at most
	// every 5 minutes.
	DataUsedBytes int64     `json:"dataUsedBytes"`
	StartedAt     time.Time `json:"startedAt,omitzero"`
	// Resources is the container's CPU and memory; nil when the server
	// process isn't running or the node has no cgroup v2.
	Resources *Resources `json:"resources,omitempty"`
	// Access is how the server's operators and allowlist differ from the
	// access file; nil until the server's files were prepared.
	Access *AccessReport `json:"access,omitempty"`
	// BedrockAccess is what Bedrock Dedicated Server's own files list.
	BedrockAccess *BedrockAccessReport `json:"bedrockAccess,omitempty"`
	Installation  *Installation        `json:"installation,omitempty"`
	// Question is what the game asks in the console before it opens the world,
	// while it waits for an answer.
	Question *Question `json:"question,omitempty"`
}

// Question is what Forge before Minecraft 1.14, or a mod for it, asks before a
// world is opened, as far as the agent recognizes it in the log. It never answers. Someone can, with the console
// command "fml confirm" or "fml cancel", and a stop cancels it. Message is for
// display only: mods can write it, or print something that looks the same.
type Question struct {
	Message string `json:"message"`
	// MoreLines counts the lines that were cut or left out at the end of
	// Message.
	MoreLines int       `json:"moreLines,omitempty"`
	AskedAt   time.Time `json:"askedAt"`
}

// Installation describes this boot. Download counters include only verified
// game artifacts fetched by the agent, excluding modpacks, third-party
// installer traffic and image pulls. Times count completed phases.
type Installation struct {
	Phase          string    `json:"phase"`
	PhaseStartedAt time.Time `json:"phaseStartedAt"`
	// Cache is absent until checked, then empty, partial, mismatch or verified.
	Cache string `json:"cache,omitempty"`
	// Source is cache, direct, or mirror for the game artifacts.
	Source string `json:"source,omitempty"`
	// Artifact is the expected digest of the transfer in progress.
	Artifact      string `json:"artifact,omitempty"`
	Downloads     int    `json:"downloads"`
	DownloadBytes int64  `json:"downloadBytes"`
	MirrorHits    int    `json:"mirrorHits,omitempty"`
	MirrorMisses  int    `json:"mirrorMisses,omitempty"`
	// MirrorFallbacks counts files the download cache didn't deliver, which then
	// came from their own site.
	MirrorFallbacks  int   `json:"mirrorFallbacks,omitempty"`
	CheckCacheMillis int64 `json:"checkCacheMillis"`
	DownloadMillis   int64 `json:"downloadMillis"`
	InstallMillis    int64 `json:"installMillis"`
	ContentMillis    int64 `json:"contentMillis"`
	StartupMillis    int64 `json:"startupMillis"`
}

// Resources is the container's CPU and memory, read from cgroup v2 about
// every 10 seconds while the server process runs.
type Resources struct {
	// At is when the values were read.
	At time.Time `json:"at"`
	// Session is random per agent process (the container), so a reader
	// recognizes a reset of CPUUsageMicros by a container restart.
	Session string `json:"session"`
	// CPUUsageMicros is the CPU time the container used since it started,
	// in microseconds.
	CPUUsageMicros uint64 `json:"cpuUsageMicros"`
	// CPUMillis is the average CPU use over the last ~10 seconds, in
	// millicores; 0 until there are two readings.
	CPUMillis int64 `json:"cpuMillis"`
	// CPULimitMillis is the CPU limit in millicores; 0 without a limit.
	CPULimitMillis int64 `json:"cpuLimitMillis,omitempty"`
	// MemoryBytes is the working set: memory in use without the inactive
	// file cache.
	MemoryBytes int64 `json:"memoryBytes"`
	// MemoryLimitBytes is the memory limit; 0 without a limit.
	MemoryLimitBytes int64 `json:"memoryLimitBytes,omitempty"`
	// Heap is the Java heap from the server's GC log; nil until the first
	// collection, or when the log's format is not recognized.
	Heap *Heap `json:"heap,omitempty"`
}

// Heap is the Java heap after the last garbage collection.
type Heap struct {
	// UsedBytes is the heap in use after the last collection: live data.
	UsedBytes int64 `json:"usedBytes"`
	// MaxBytes is the heap's maximum size.
	MaxBytes int64 `json:"maxBytes"`
	// At is when the agent read the collection.
	At time.Time `json:"at"`
}

// AccessReport compares the server's ops.json, whitelist.json and the
// white-list property with the access file the lists were last asserted
// from, by UUID (lowercase, with dashes). Additions are capped at 32 per
// list and counted in MoreAdded beyond that; removals are never capped, as
// the access file holds at most 64 operators and 256 players.
type AccessReport struct {
	// Generation is the access file's generation (runtime/v1
	// Access.Generation) the lists were last asserted from.
	Generation int64 `json:"generation"`
	// OperatorsAdded are operators in ops.json that the access file does
	// not list, or lists at another level or bypassesPlayerLimit.
	OperatorsAdded []AccessOperator `json:"operatorsAdded,omitempty"`
	// OperatorsRemoved are operators in the access file missing from
	// ops.json.
	OperatorsRemoved []AccessPlayer `json:"operatorsRemoved,omitempty"`
	// PlayersAdded are players in whitelist.json the access file does not
	// list.
	PlayersAdded []AccessPlayer `json:"playersAdded,omitempty"`
	// PlayersRemoved are players in the access file with a known UUID that
	// are missing from whitelist.json.
	PlayersRemoved []AccessPlayer `json:"playersRemoved,omitempty"`
	// AllowlistEnabled is the server's white-list, set only when it differs
	// from the access file.
	AllowlistEnabled *bool `json:"allowlistEnabled,omitempty"`
	// MoreAdded counts additions left out by the caps.
	MoreAdded int32 `json:"moreAdded,omitempty"`
	// Invalid counts entries left out for a bad UUID or name, or a level
	// outside 1 to 4.
	Invalid int32 `json:"invalid,omitempty"`
	// Error says which file could not be read; the lists are then empty,
	// which does not mean "in sync".
	Error string `json:"error,omitempty"`
}

// BedrockAccessReport is the content of permissions.json and allowlist.json,
// in-game changes included. Unlike AccessReport it holds the lists in full,
// so a reader learns the XUID behind a name once the player has joined.
type BedrockAccessReport struct {
	// Generation is the access file's generation the lists were last
	// asserted from, 0 if never.
	Generation int64 `json:"generation"`
	// Operators are at most 64. The server stores no name for them, so it is
	// empty for those not on the allowlist.
	Operators []BedrockPlayer `json:"operators,omitempty"`
	// Allowlist is at most 256 players, also while it is off. An entry
	// without an XUID waits for the player to join.
	Allowlist []BedrockPlayer `json:"allowlist,omitempty"`
	// More counts entries left out by the caps or for a bad XUID or name.
	More int32 `json:"more,omitempty"`
	// Error says which file could not be read; its list is then empty.
	Error string `json:"error,omitempty"`
}

// BedrockPlayer is a player in a BedrockAccessReport.
type BedrockPlayer struct {
	XUID string `json:"xuid,omitempty"`
	Name string `json:"name,omitempty"`
}

// AccessOperator is an operator in an AccessReport.
type AccessOperator struct {
	UUID                string `json:"uuid"`
	Name                string `json:"name"`
	Level               int32  `json:"level"`
	BypassesPlayerLimit bool   `json:"bypassesPlayerLimit,omitempty"`
}

// AccessPlayer is a player in an AccessReport.
type AccessPlayer struct {
	UUID string `json:"uuid"`
	Name string `json:"name"`
}

// VoiceStatus is diagnostic only. Never expose voice IDs, control
// capabilities, addresses or game credentials through the status API.
type VoiceStatus struct {
	Sessions      []VoiceSession `json:"sessions,omitempty"`
	Probe         bool           `json:"probe"`
	Gateways      int            `json:"gateways"`
	Registrations int            `json:"registrations"`
	Flows         int            `json:"flows"`
	Bidirectional int            `json:"bidirectional"`
}

// VoiceSession is a bounded sample for debugging one-way audio. Number
// identifies a local flow within this boot only. No player identifiers.
type VoiceSession struct {
	Number     uint64 `json:"number"`
	ToPlugin   uint64 `json:"toPlugin"`
	FromPlugin uint64 `json:"fromPlugin"`
	Handoffs   uint64 `json:"handoffs"`
}

// Ticks describes completed game ticks in one recent observation window.
type Ticks struct {
	At   time.Time `json:"at"`
	TPS  float64   `json:"tps"`
	MSPT *float64  `json:"mspt,omitempty"`
}

// Roster is a live snapshot. Status samples may show only some players.
type Roster struct {
	Names    []string `json:"names"`
	Complete bool     `json:"complete"`
	// XUIDs are the Xbox user IDs by name on Bedrock Dedicated Server.
	XUIDs map[string]string `json:"xuids,omitempty"`
}

// Players is the player count from the server's own status response.
type Players struct {
	Online int32 `json:"online"`
	Max    int32 `json:"max"`
}

// ConsoleRequest runs one console command. Command is a single line of at
// most 1024 characters without control characters, without a leading "/".
type ConsoleRequest struct {
	Command string `json:"command"`
}

// BackupRequest asks for an archive of the data directory, uploaded as a
// multipart upload through pre-signed part URLs. The operator completes the
// upload itself (listing the parts), verifies the archive and copies it to
// its final key; the agent never sees credentials.
//
// The archive is a tar stream compressed with zstd (.tar.zst) whose root is
// the data directory, without logs, crash reports, caches the runtime or its
// loader rebuilds, scratch space and lock files (docs/jobs.md of the server
// lists them). A running server is archived between "save-off" +
// "save-all flush" (after the save completed) and "save-on", so the world
// on disk is consistent and the server keeps running. The game writes the
// players' files meanwhile too. The archive has them as they were right after
// the save, and the backup fails if somebody was seen to leave in between at
// every attempt. Data that mods and plugins keep elsewhere can be newer than
// the world. Folia has no
// save-all, so a live backup of a Folia server fails (saving is turned back
// on and nothing is uploaded); Folia servers are backed up from the stopped
// volume.
type BackupRequest struct {
	// ID identifies the operation. Repeating a request with the same ID
	// returns the existing operation instead of starting another.
	ID     string `json:"id"`
	Upload Upload `json:"upload"`
}

// The agent refuses an Upload whose PartSize is outside these bounds.
const (
	// MinPartSize is S3's minimum size of every part but the last.
	MinPartSize = 5 << 20
	// MaxPartSize is below S3's 5 GiB: it bounds the spool file a part
	// takes on the data volume (parts over 16 MiB are not held in memory)
	// and how long a stalled upload of one keeps a live backup's saving off.
	MaxPartSize = 512 << 20
)

// Upload is a pre-signed multipart upload.
type Upload struct {
	// PartURLs are pre-signed PUT URLs for parts 1 to len(PartURLs), in
	// order, at most 10000 (S3's limit). The archive must fit: the agent
	// fails the backup instead of uploading more than
	// len(PartURLs) * PartSize bytes or MaxBytes.
	PartURLs []string `json:"partURLs"`
	// PartSize is the size of every part but the last, from MinPartSize
	// to MaxPartSize.
	PartSize int64 `json:"partSize"`
	// MaxBytes caps the archive.
	MaxBytes int64 `json:"maxBytes"`
}

// OperationPhase is the phase of a backup or job.
type OperationPhase string

const (
	PhaseRunning   OperationPhase = "Running"
	PhaseSucceeded OperationPhase = "Succeeded"
	PhaseFailed    OperationPhase = "Failed"
)

// BackupOperation reports a backup.
type BackupOperation struct {
	ID      string         `json:"id"`
	Phase   OperationPhase `json:"phase"`
	Message string         `json:"message,omitempty"`
	// SizeBytes is the archive size uploaded so far.
	SizeBytes int64 `json:"sizeBytes"`
	// Parts is the number of parts uploaded so far.
	Parts int `json:"parts"`
	// SHA256 is the hex digest the agent computed. Informational only: the
	// operator computes its own.
	SHA256 string `json:"sha256,omitempty"`
}

// MaxPauseSeconds bounds PauseRequest.MaxSeconds.
const MaxPauseSeconds = 600

// PauseRequest pauses the running server's saves.
type PauseRequest struct {
	// ID identifies the pause. Repeating a request with the same ID waits
	// for that pause and keeps its deadline.
	ID string `json:"id"`
	// MaxSeconds is how long saving may stay off, from 1 to
	// MaxPauseSeconds, counted from the first request.
	MaxSeconds int `json:"maxSeconds"`
}

// PauseResponse answers a pause once the world is flushed.
type PauseResponse struct {
	// AlreadyOff: saving was off before the pause, and stays off after it.
	AlreadyOff bool `json:"alreadyOff"`
}

// ResumeRequest ends a pause. An ID that is not paused, also one the agent
// does not know (after a restart, say), touches nothing.
type ResumeRequest struct {
	ID string `json:"id"`
}

// ResumeResponse answers a resume.
type ResumeResponse struct {
	// Expired is false only when the pause had flushed the world and still
	// held saving off when its first resume arrived. It is true once the
	// pause's deadline, a stop or its failure ended it, and for an ID the
	// agent does not know (after a restart, say). A repeated resume gets the
	// same answer, at least until the next pause starts.
	Expired bool `json:"expired"`
}

// JobRequest is the request of a one-shot Job. Exactly one field is set.
type JobRequest struct {
	// Backup archives the (stopped) data directory and uploads it.
	Backup *BackupRequest `json:"backup,omitempty"`
	// Restore fills an empty data directory from an archive.
	Restore *RestoreRequest `json:"restore,omitempty"`
}

// RestoreRequest downloads an archive, verifies it and extracts it into the
// data directory, which must be empty. Formats (.zip, .tar, .tar.gz,
// .tar.zst) are detected from the content; zstd frames may use a window of at
// most 32 MiB, so archives made with "zstd --long" or "--ultra -21"/"-22" are
// refused. Entries that would escape the data directory, links pointing
// out of it, and devices are rejected. A single
// top-level directory that contains server.properties is stripped, so
// archives of the server folder itself work; an archive of a world folder
// (level.dat at its root, or in a single top-level directory) becomes the
// world directory "world", which is also the level-name the runtime uses.
// A Bedrock world becomes "worlds/world".
type RestoreRequest struct {
	// ResetDimension optionally regenerates terrain in the restored Java copy.
	// Valid values are "nether" and "end".
	ResetDimension string `json:"resetDimension,omitempty"`

	// URL is an https URL (a pre-signed URL for backups).
	URL string `json:"url"`
	// Checksum is "<algorithm>:<hex>" (sha256 or sha512); the restore fails
	// on mismatch before extracting anything.
	Checksum string `json:"checksum"`
	// MaxBytes caps both the download and the extracted size.
	MaxBytes int64 `json:"maxBytes"`
}

// JobResult is written to /dev/termination-log.
type JobResult struct {
	Phase   OperationPhase    `json:"phase"`
	Message string            `json:"message,omitempty"`
	Backup  *BackupOperation  `json:"backup,omitempty"`
	Restore *RestoreResult    `json:"restore,omitempty"`
	Runtime *RuntimeSelection `json:"runtime,omitempty"`
}

// RuntimeSelection records a checked candidate. This compact receipt fits
// the termination log and contains no URLs or executable arguments.
type RuntimeSelection struct {
	Type          string `json:"type"`
	Version       string `json:"version"`
	LoaderVersion string `json:"loaderVersion,omitempty"`
	Build         string `json:"build,omitempty"`
	JavaMajor     int    `json:"javaMajor"`
	DataVersion   int32  `json:"dataVersion"`
	InstallSHA256 string `json:"installSHA256,omitempty"`
}

// RestoreResult describes the restored data.
type RestoreResult struct {
	// ResetDimension acknowledges the reset before the volume is adopted.
	ResetDimension string    `json:"resetDimension,omitempty"`
	World          WorldInfo `json:"world"`
}

// WorldInfo describes the world found in a data directory. It is a hint
// read from files plugins, mods and users control.
type WorldInfo struct {
	// DataVersion is the DataVersion in the main world's level.dat, 0 when
	// there is no world.
	DataVersion int32 `json:"dataVersion"`
	// SoftwareType is the software the data was last used with, detected
	// from the files in it (Paper stands for every server with Bukkit's
	// world layout), empty when unknown.
	SoftwareType string `json:"softwareType,omitempty"`
}
