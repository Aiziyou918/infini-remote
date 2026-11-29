package core

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/infini-remote/infini-remote/internal/platform"
	"github.com/infini-remote/infini-remote/pkg/protocol"
)

// Ledger persists idempotency records, workspaces, jobs, and artifacts in SQLite WAL mode.
type Ledger struct {
	db *sql.DB

	inflightMu sync.Mutex
	inflight   map[string]*inflightEntry
}

type inflightEntry struct {
	paramsHash string
	done       chan struct{}
	resultJSON []byte
	rpcErr     *protocol.RPCError
	jobID      string
}

type RequestRecord struct {
	RequestID  string
	Method     string
	ParamsHash string
	State      string // pending, applied, failed, unknown
	ResultJSON string
	ErrorJSON  string
	JobID      string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

type StoredJob struct {
	Info         protocol.JobInfo
	JobToken     string
	ShimEndpoint string
	LogDir       string
}

func OpenLedger(stateDir string) (*Ledger, error) {
	if err := platform.EnsureStateDir(stateDir); err != nil {
		return nil, fmt.Errorf("mkdir state dir: %w", err)
	}
	dbPath := filepath.Join(stateDir, "ledger.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite ledger: %w", err)
	}
	db.SetMaxOpenConns(1) // SQLite single-writer serialization prevents SQLITE_BUSY under concurrent RPCs.

	pragmas := []string{
		"PRAGMA busy_timeout=5000;",
		"PRAGMA journal_mode=WAL;",
		"PRAGMA synchronous=NORMAL;",
		"PRAGMA foreign_keys=ON;",
	}
	for _, p := range pragmas {
		var perr error
		for attempt := 0; attempt < 10; attempt++ {
			if _, perr = db.Exec(p); perr == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if perr != nil {
			_ = db.Close()
			return nil, fmt.Errorf("sqlite pragma %q: %w", p, perr)
		}
	}

	schema := `
CREATE TABLE IF NOT EXISTS requests (
	request_id  TEXT PRIMARY KEY,
	method      TEXT NOT NULL,
	params_hash TEXT NOT NULL,
	state       TEXT NOT NULL,
	result_json TEXT,
	error_json  TEXT,
	job_id      TEXT,
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS workspaces (
	name              TEXT PRIMARY KEY,
	root_path         TEXT NOT NULL,
	env_config_json   TEXT,
	env_snapshot_json TEXT,
	env_cached_at     TEXT,
	created_at        TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS jobs (
	job_id        TEXT PRIMARY KEY,
	request_id    TEXT NOT NULL,
	workspace     TEXT,
	command       TEXT,
	argv_json     TEXT,
	cwd           TEXT NOT NULL,
	pty           INTEGER NOT NULL DEFAULT 0,
	state         TEXT NOT NULL,
	pid           INTEGER NOT NULL DEFAULT 0,
	job_token     TEXT NOT NULL,
	shim_endpoint TEXT NOT NULL,
	log_dir       TEXT NOT NULL,
	exit_code     INTEGER,
	exit_reason   TEXT,
	survival_mode TEXT,
	started_at    TEXT NOT NULL,
	finished_at   TEXT
);

CREATE TABLE IF NOT EXISTS artifacts (
	artifact_id TEXT PRIMARY KEY,
	workspace   TEXT NOT NULL,
	job_id      TEXT,
	rel_path    TEXT NOT NULL,
	size        INTEGER NOT NULL,
	sha256      TEXT NOT NULL,
	created_at  TEXT NOT NULL
);
CREATE INDEX IF NOT EXISTS requests_by_state ON requests (state);
CREATE INDEX IF NOT EXISTS jobs_by_state ON jobs (state);
CREATE INDEX IF NOT EXISTS jobs_by_start ON jobs (rtrim(started_at, 'Z'));
CREATE INDEX IF NOT EXISTS jobs_by_workspace_start ON jobs (workspace, rtrim(started_at, 'Z'));
CREATE INDEX IF NOT EXISTS artifacts_by_creation ON artifacts (rtrim(created_at, 'Z'));
`
	if _, err := db.Exec(schema); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("init sqlite schema: %w", err)
	}

	return &Ledger{
		db:       db,
		inflight: make(map[string]*inflightEntry),
	}, nil
}

func (l *Ledger) Close() error {
	if l == nil || l.db == nil {
		return nil
	}
	return l.db.Close()
}

// CanonicalParamsHash computes a stable SHA-256 digest of method + JSON-normalized parameters.
func CanonicalParamsHash(method string, normalized any) (string, error) {
	b, err := json.Marshal(normalized)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(append([]byte(method+"\x00"), b...))
	return hex.EncodeToString(sum[:]), nil
}

// AcquireRequest reserves request_id atomically for a side-effecting operation.
// Returns:
// - (entry, nil, false, nil) when caller is the sole executor for this request_id; caller MUST invoke FinishRequest(entry, ...).
// - (nil, existingRecord, true, nil) when request_id was already recorded with identical params_hash (replayed or waited on inflight).
// - (nil, nil, false, E_IDEMPOTENCY_MISMATCH) when request_id exists with different params_hash.
func (l *Ledger) AcquireRequest(ctx context.Context, requestID, method, paramsHash string) (*inflightEntry, *RequestRecord, bool, error) {
	if requestID == "" {
		return nil, nil, false, protocol.NewError(protocol.ErrInvalidParams, false, protocol.SideEffectNone, "request_id is required for side-effecting operation", "Generate a unique request_id before calling and reuse it on retries.", nil)
	}

	for {
		l.inflightMu.Lock()
		if existing, ok := l.inflight[requestID]; ok {
			if existing.paramsHash != paramsHash {
				l.inflightMu.Unlock()
				return nil, nil, false, protocol.IdempotencyMismatchError(requestID)
			}
			done := existing.done
			l.inflightMu.Unlock()
			select {
			case <-done:
				rec, err := l.GetRequest(requestID)
				if err != nil {
					return nil, nil, false, err
				}
				if rec != nil {
					return nil, rec, true, nil
				}
				// Re-loop if somehow cleared.
				continue
			case <-ctx.Done():
				return nil, nil, false, ctx.Err()
			}
		}

		// Not currently inflight in memory; check SQLite ledger atomically.
		now := time.Now().UTC().Format(time.RFC3339Nano)
		res, err := l.db.Exec(
			`INSERT OR IGNORE INTO requests (request_id, method, params_hash, state, created_at, updated_at) VALUES (?, ?, ?, 'pending', ?, ?)`,
			requestID, method, paramsHash, now, now,
		)
		if err != nil {
			l.inflightMu.Unlock()
			return nil, nil, false, err
		}
		rows, _ := res.RowsAffected()
		if rows == 1 {
			entry := &inflightEntry{
				paramsHash: paramsHash,
				done:       make(chan struct{}),
			}
			l.inflight[requestID] = entry
			l.inflightMu.Unlock()
			return entry, nil, false, nil
		}

		l.inflightMu.Unlock()
		// Existing row in SQLite.
		rec, err := l.GetRequest(requestID)
		if err != nil {
			return nil, nil, false, err
		}
		if rec == nil {
			continue
		}
		if rec.ParamsHash != paramsHash || rec.Method != method {
			return nil, nil, false, protocol.IdempotencyMismatchError(requestID)
		}
		return nil, rec, true, nil
	}
}

func (l *Ledger) AttachRequestJob(requestID, jobID string) error {
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := l.db.Exec(`UPDATE requests SET job_id=?, updated_at=? WHERE request_id=?`, jobID, now, requestID)
	return err
}

func (l *Ledger) FinishRequest(requestID string, entry *inflightEntry, state string, result any, rpcErr *protocol.RPCError, jobID string) error {
	var resJSON, errJSON string
	if result != nil {
		if b, err := json.Marshal(result); err == nil {
			resJSON = string(b)
		}
	}
	if rpcErr != nil {
		if b, err := json.Marshal(rpcErr); err == nil {
			errJSON = string(b)
		}
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := l.db.Exec(
		`UPDATE requests SET state=?, result_json=?, error_json=?, job_id=COALESCE(NULLIF(?, ''), job_id), updated_at=? WHERE request_id=?`,
		state, resJSON, errJSON, jobID, now, requestID,
	)

	if entry != nil {
		entry.resultJSON = []byte(resJSON)
		entry.rpcErr = rpcErr
		entry.jobID = jobID
		l.inflightMu.Lock()
		delete(l.inflight, requestID)
		close(entry.done)
		l.inflightMu.Unlock()
	}
	return err
}

func (l *Ledger) GetRequest(requestID string) (*RequestRecord, error) {
	row := l.db.QueryRow(
		`SELECT request_id, method, params_hash, state, COALESCE(result_json,''), COALESCE(error_json,''), COALESCE(job_id,''), created_at, updated_at FROM requests WHERE request_id=?`,
		requestID,
	)
	var rec RequestRecord
	var cAt, uAt string
	if err := row.Scan(&rec.RequestID, &rec.Method, &rec.ParamsHash, &rec.State, &rec.ResultJSON, &rec.ErrorJSON, &rec.JobID, &cAt, &uAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, cAt)
	rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, uAt)
	return &rec, nil
}

func (l *Ledger) ListPendingRequests() ([]RequestRecord, error) {
	rows, err := l.db.Query(`SELECT request_id, method, params_hash, state, COALESCE(result_json,''), COALESCE(error_json,''), COALESCE(job_id,''), created_at, updated_at FROM requests WHERE state='pending'`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RequestRecord
	for rows.Next() {
		var rec RequestRecord
		var cAt, uAt string
		if err := rows.Scan(&rec.RequestID, &rec.Method, &rec.ParamsHash, &rec.State, &rec.ResultJSON, &rec.ErrorJSON, &rec.JobID, &cAt, &uAt); err != nil {
			return nil, err
		}
		rec.CreatedAt, _ = time.Parse(time.RFC3339Nano, cAt)
		rec.UpdatedAt, _ = time.Parse(time.RFC3339Nano, uAt)
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (l *Ledger) MarkRequestUnknown(requestID, reason string) error {
	errObj := protocol.OutcomeUnknownError(reason, map[string]any{"request_id": requestID})
	b, _ := json.Marshal(errObj)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	_, err := l.db.Exec(`UPDATE requests SET state='unknown', error_json=?, updated_at=? WHERE request_id=?`, string(b), now, requestID)
	return err
}

// ---- Workspaces ----

type StoredWorkspace struct {
	Info        protocol.WorkspaceInfo
	EnvSnapshot map[string]string
	configJSON  string
	cachedAt    string
	createdAt   string
}

func (l *Ledger) SaveWorkspace(name, rootPath string, envCfg *protocol.WorkspaceEnvConfig, envSnap map[string]string) (*StoredWorkspace, error) {
	now := time.Now().UTC()
	var cfgJSON string
	if envCfg != nil {
		b, _ := json.Marshal(envCfg)
		cfgJSON = string(b)
	}
	snapJSON, cachedAt := encodeWorkspaceSnapshot(envSnap, now)
	row := l.db.QueryRow(
		`INSERT INTO workspaces (name, root_path, env_config_json, env_snapshot_json, env_cached_at, created_at)
		 VALUES (?, ?, ?, ?, ?, ?)
		 ON CONFLICT(name) DO UPDATE SET root_path=excluded.root_path, env_config_json=excluded.env_config_json, env_snapshot_json=excluded.env_snapshot_json, env_cached_at=excluded.env_cached_at
		 RETURNING name, root_path, env_config_json, env_snapshot_json, env_cached_at, created_at`,
		name, rootPath, cfgJSON, snapJSON, cachedAt, now.Format(time.RFC3339Nano),
	)
	return scanWorkspaceRow(row)
}

func encodeWorkspaceSnapshot(envSnap map[string]string, now time.Time) (data, cachedAt string) {
	if len(envSnap) == 0 {
		return "", ""
	}
	b, _ := json.Marshal(envSnap)
	return string(b), now.Format(time.RFC3339Nano)
}

// ReloadWorkspaceEnv updates only the snapshot captured from the row read before setup ran.
func (l *Ledger) ReloadWorkspaceEnv(ctx context.Context, previous *StoredWorkspace, envSnap map[string]string) (*StoredWorkspace, error) {
	snapJSON, cachedAt := encodeWorkspaceSnapshot(envSnap, time.Now().UTC())
	row := l.db.QueryRowContext(ctx,
		`UPDATE workspaces SET env_snapshot_json=?, env_cached_at=?
		 WHERE name=? AND root_path=? AND COALESCE(env_config_json,'')=?
		   AND COALESCE(env_cached_at,'')=? AND created_at=?
		 RETURNING name, root_path, COALESCE(env_config_json,''), env_snapshot_json, env_cached_at, created_at`,
		snapJSON, cachedAt, previous.Info.Name, previous.Info.RootPath, previous.configJSON, previous.cachedAt, previous.createdAt,
	)
	return scanWorkspaceRow(row)
}

func (l *Ledger) GetWorkspace(name string) (*StoredWorkspace, error) {
	row := l.db.QueryRow(`SELECT name, root_path, COALESCE(env_config_json,''), COALESCE(env_snapshot_json,''), COALESCE(env_cached_at,''), created_at FROM workspaces WHERE name=?`, name)
	return scanWorkspaceRow(row)
}

func (l *Ledger) ListWorkspaces() ([]StoredWorkspace, error) {
	rows, err := l.db.Query(`SELECT name, root_path, COALESCE(env_config_json,''), COALESCE(env_snapshot_json,''), COALESCE(env_cached_at,''), created_at FROM workspaces ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredWorkspace
	for rows.Next() {
		sw, err := scanWorkspaceRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *sw)
	}
	return out, rows.Err()
}

func (l *Ledger) RemoveWorkspace(name string) error {
	_, err := l.db.Exec(`DELETE FROM workspaces WHERE name=?`, name)
	return err
}

func scanWorkspaceRow(row *sql.Row) (*StoredWorkspace, error) {
	var name, root, cfgJSON, snapJSON, cachedAt, createdAt string
	if err := row.Scan(&name, &root, &cfgJSON, &snapJSON, &cachedAt, &createdAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return decodeStoredWorkspace(name, root, cfgJSON, snapJSON, cachedAt, createdAt), nil
}

func scanWorkspaceRows(rows *sql.Rows) (*StoredWorkspace, error) {
	var name, root, cfgJSON, snapJSON, cachedAt, createdAt string
	if err := rows.Scan(&name, &root, &cfgJSON, &snapJSON, &cachedAt, &createdAt); err != nil {
		return nil, err
	}
	return decodeStoredWorkspace(name, root, cfgJSON, snapJSON, cachedAt, createdAt), nil
}

func decodeStoredWorkspace(name, root, cfgJSON, snapJSON, cachedAt, createdAt string) *StoredWorkspace {
	sw := &StoredWorkspace{
		Info: protocol.WorkspaceInfo{
			Name:     name,
			RootPath: root,
		},
		configJSON: cfgJSON,
		cachedAt:   cachedAt,
		createdAt:  createdAt,
	}
	sw.Info.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	if cfgJSON != "" {
		var cfg protocol.WorkspaceEnvConfig
		if json.Unmarshal([]byte(cfgJSON), &cfg) == nil {
			sw.Info.EnvConfig = &cfg
		}
	}
	if snapJSON != "" {
		var snap map[string]string
		if json.Unmarshal([]byte(snapJSON), &snap) == nil {
			sw.EnvSnapshot = snap
			sw.Info.EnvCount = len(snap)
		}
	}
	if cachedAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, cachedAt); err == nil {
			sw.Info.EnvCachedAt = &t
		}
	}
	return sw
}

// ---- Jobs ----

func (l *Ledger) InsertJob(j StoredJob) error {
	argvJSON, _ := json.Marshal(j.Info.Argv)
	ptyInt := 0
	if j.Info.PTY {
		ptyInt = 1
	}
	var exitCode any
	if j.Info.ExitCode != nil {
		exitCode = *j.Info.ExitCode
	}
	var finAt any
	if j.Info.FinishedAt != nil {
		finAt = j.Info.FinishedAt.Format(time.RFC3339Nano)
	}
	_, err := l.db.Exec(
		`INSERT INTO jobs (job_id, request_id, workspace, command, argv_json, cwd, pty, state, pid, job_token, shim_endpoint, log_dir, exit_code, exit_reason, survival_mode, started_at, finished_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		j.Info.JobID, j.Info.RequestID, j.Info.Workspace, j.Info.Command, string(argvJSON),
		j.Info.Cwd, ptyInt, string(j.Info.State), j.Info.PID, j.JobToken, j.ShimEndpoint, j.LogDir,
		exitCode, j.Info.ExitReason, j.Info.SurvivalMode, j.Info.StartedAt.UTC().Format(time.RFC3339Nano), finAt,
	)
	return err
}

func (l *Ledger) UpdateJobState(jobID string, state protocol.JobState, pid int, exitCode *int, exitReason string, finishedAt *time.Time) error {
	var ec any
	if exitCode != nil {
		ec = *exitCode
	}
	var fin any
	if finishedAt != nil {
		fin = finishedAt.UTC().Format(time.RFC3339Nano)
	}
	_, err := l.db.Exec(
		`UPDATE jobs SET state=?, pid=CASE WHEN ?>0 THEN ? ELSE pid END, exit_code=?, exit_reason=?, finished_at=?
		 WHERE job_id=? AND (state IN ('pending','running') OR (state='unknown' AND (? IS NOT NULL OR (?='running' AND ?>0))))`,
		string(state), pid, pid, ec, exitReason, fin, jobID, ec, string(state), pid,
	)
	return err
}

func (l *Ledger) GetJob(jobID string) (*StoredJob, error) {
	row := l.db.QueryRow(`SELECT job_id, request_id, COALESCE(workspace,''), COALESCE(command,''), COALESCE(argv_json,''), cwd, pty, state, pid, job_token, shim_endpoint, log_dir, exit_code, COALESCE(exit_reason,''), COALESCE(survival_mode,''), started_at, COALESCE(finished_at,'') FROM jobs WHERE job_id=?`, jobID)
	return scanJobRow(row)
}

func (l *Ledger) ListJobs(workspace string, limit int) ([]StoredJob, error) {
	if limit <= 0 {
		limit = 50
	}
	var rows *sql.Rows
	var err error
	if workspace != "" {
		rows, err = l.db.Query(`SELECT job_id, request_id, COALESCE(workspace,''), COALESCE(command,''), COALESCE(argv_json,''), cwd, pty, state, pid, job_token, shim_endpoint, log_dir, exit_code, COALESCE(exit_reason,''), COALESCE(survival_mode,''), started_at, COALESCE(finished_at,'') FROM jobs WHERE workspace=? ORDER BY rtrim(started_at, 'Z') DESC LIMIT ?`, workspace, limit)
	} else {
		rows, err = l.db.Query(`SELECT job_id, request_id, COALESCE(workspace,''), COALESCE(command,''), COALESCE(argv_json,''), cwd, pty, state, pid, job_token, shim_endpoint, log_dir, exit_code, COALESCE(exit_reason,''), COALESCE(survival_mode,''), started_at, COALESCE(finished_at,'') FROM jobs ORDER BY rtrim(started_at, 'Z') DESC LIMIT ?`, limit)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredJob
	for rows.Next() {
		j, err := scanJobRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

func (l *Ledger) ListActiveJobs() ([]StoredJob, error) {
	rows, err := l.db.Query(`SELECT job_id, request_id, COALESCE(workspace,''), COALESCE(command,''), COALESCE(argv_json,''), cwd, pty, state, pid, job_token, shim_endpoint, log_dir, exit_code, COALESCE(exit_reason,''), COALESCE(survival_mode,''), started_at, COALESCE(finished_at,'') FROM jobs WHERE state IN ('pending','running')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredJob
	for rows.Next() {
		j, err := scanJobRows(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

func scanJobRow(row *sql.Row) (*StoredJob, error) {
	var j StoredJob
	var argvJSON, state, startedAt, finishedAt string
	var ptyInt int
	var exitCode sql.NullInt64
	if err := row.Scan(&j.Info.JobID, &j.Info.RequestID, &j.Info.Workspace, &j.Info.Command, &argvJSON, &j.Info.Cwd, &ptyInt, &state, &j.Info.PID, &j.JobToken, &j.ShimEndpoint, &j.LogDir, &exitCode, &j.Info.ExitReason, &j.Info.SurvivalMode, &startedAt, &finishedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	return finalizeStoredJob(&j, argvJSON, state, ptyInt, exitCode, startedAt, finishedAt), nil
}

func scanJobRows(rows *sql.Rows) (*StoredJob, error) {
	var j StoredJob
	var argvJSON, state, startedAt, finishedAt string
	var ptyInt int
	var exitCode sql.NullInt64
	if err := rows.Scan(&j.Info.JobID, &j.Info.RequestID, &j.Info.Workspace, &j.Info.Command, &argvJSON, &j.Info.Cwd, &ptyInt, &state, &j.Info.PID, &j.JobToken, &j.ShimEndpoint, &j.LogDir, &exitCode, &j.Info.ExitReason, &j.Info.SurvivalMode, &startedAt, &finishedAt); err != nil {
		return nil, err
	}
	return finalizeStoredJob(&j, argvJSON, state, ptyInt, exitCode, startedAt, finishedAt), nil
}

func finalizeStoredJob(j *StoredJob, argvJSON, state string, ptyInt int, exitCode sql.NullInt64, startedAt, finishedAt string) *StoredJob {
	if argvJSON != "" {
		_ = json.Unmarshal([]byte(argvJSON), &j.Info.Argv)
	}
	j.Info.PTY = ptyInt != 0
	j.Info.State = protocol.JobState(state)
	if exitCode.Valid {
		v := int(exitCode.Int64)
		j.Info.ExitCode = &v
	}
	j.Info.StartedAt, _ = time.Parse(time.RFC3339Nano, startedAt)
	if finishedAt != "" {
		if t, err := time.Parse(time.RFC3339Nano, finishedAt); err == nil {
			j.Info.FinishedAt = &t
		}
	}
	return j
}

// ---- Artifacts ----

func (l *Ledger) SaveArtifact(a protocol.ArtifactInfo) error {
	_, err := l.db.Exec(
		`INSERT INTO artifacts (artifact_id, workspace, job_id, rel_path, size, sha256, created_at) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		a.ArtifactID, a.Workspace, a.JobID, a.Path, a.Size, a.SHA256, a.CreatedAt.UTC().Format(time.RFC3339Nano),
	)
	return err
}

func (l *Ledger) GetArtifact(artifactID string) (*protocol.ArtifactInfo, error) {
	row := l.db.QueryRow(`SELECT artifact_id, workspace, COALESCE(job_id,''), rel_path, size, sha256, created_at FROM artifacts WHERE artifact_id=?`, artifactID)
	var a protocol.ArtifactInfo
	var cAt string
	if err := row.Scan(&a.ArtifactID, &a.Workspace, &a.JobID, &a.Path, &a.Size, &a.SHA256, &cAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	a.CreatedAt, _ = time.Parse(time.RFC3339Nano, cAt)
	return &a, nil
}

func (l *Ledger) ListArtifacts(workspace, jobID string) ([]protocol.ArtifactInfo, error) {
	query := `SELECT artifact_id, workspace, COALESCE(job_id,''), rel_path, size, sha256, created_at FROM artifacts WHERE 1=1`
	var args []any
	if workspace != "" {
		query += ` AND workspace=?`
		args = append(args, workspace)
	}
	if jobID != "" {
		query += ` AND job_id=?`
		args = append(args, jobID)
	}
	query += ` ORDER BY rtrim(created_at, 'Z') DESC LIMIT 100`
	rows, err := l.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []protocol.ArtifactInfo
	for rows.Next() {
		var a protocol.ArtifactInfo
		var cAt string
		if err := rows.Scan(&a.ArtifactID, &a.Workspace, &a.JobID, &a.Path, &a.Size, &a.SHA256, &cAt); err != nil {
			return nil, err
		}
		a.CreatedAt, _ = time.Parse(time.RFC3339Nano, cAt)
		out = append(out, a)
	}
	return out, rows.Err()
}
