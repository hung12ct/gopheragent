package history

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// FileSessionManager provides file-backed session persistence.
// Sessions survive server restarts. Each session is stored as a JSON file under storagePath,
// named after its key, so keys must be valid relative file names. Where the
// file system ignores case (the default on macOS and Windows), a key that
// differs from a stored one only in case is refused instead of sharing its file.
//
// One process at a time may use a storage path: sessions are cached in memory,
// so a second one would overwrite what the first saved. Share sessions between
// processes with MySQLSessionManager.
type FileSessionManager struct {
	sessions        map[string]*Session
	behaviors       map[string]string
	lastSumLen      map[string]int // messages already summarized
	summaries       summaryRuns
	updatedAt       map[string]time.Time
	deletedAt       map[string]time.Time
	titles          map[string]string
	storage         string
	mu              sync.RWMutex
	SystemPrompt    string
	SummaryProvider SummaryProvider // if nil, background summarization is disabled
	// PromptVersion: see InMemSessionManager.PromptVersion. Same semantics.
	PromptVersion string

	// fileLocks serialize each key's file writes and deletes (persist's
	// snapshot through its rename, and Delete's purge through its remove),
	// so a Delete never interleaves with a write and leaves the file
	// behind. Striped by key hash: fixed memory, no allocation.
	fileLocks [fileLockStripes]sync.Mutex
}

const fileLockStripes = 64

// fileLock returns the stripe guarding sessionKey's file (FNV-1a).
func (sm *FileSessionManager) fileLock(sessionKey string) *sync.Mutex {
	h := uint32(2166136261)
	for i := 0; i < len(sessionKey); i++ {
		h ^= uint32(sessionKey[i])
		h *= 16777619
	}
	return &sm.fileLocks[h%fileLockStripes]
}

// WithPromptVersion sets the prompt version tag and returns the manager
// for fluent chaining.
func (sm *FileSessionManager) WithPromptVersion(version string) *FileSessionManager {
	sm.PromptVersion = version
	return sm
}

// fileSessionWrapper is the persisted JSON shape on disk. Behavior /
// UpdatedAt / DeletedAt / Title sit alongside the Session blob so they
// survive process restarts without needing a Session struct change.
type fileSessionWrapper struct {
	Session  Session `json:"session"`
	Behavior string  `json:"behavior,omitempty"`
	// Summarized counts the messages Behavior already covers.
	Summarized int        `json:"summarized_messages,omitempty"`
	UpdatedAt  time.Time  `json:"updated_at,omitempty"`
	DeletedAt  *time.Time `json:"deleted_at,omitempty"`
	Title      string     `json:"title,omitempty"`
}

// NewFileSessionManager creates a file-backed session manager.
// storagePath is the directory where session JSON files are stored.
// An optional systemPrompt can be provided; defaults to a generic assistant prompt.
func NewFileSessionManager(storagePath string, systemPrompt ...string) (*FileSessionManager, error) {
	if storagePath != "" {
		if err := os.MkdirAll(storagePath, 0o755); err != nil {
			return nil, fmt.Errorf("failed to create session storage directory: %w", err)
		}
	}
	sp := "You are an AI assistant."
	if len(systemPrompt) > 0 && systemPrompt[0] != "" {
		sp = systemPrompt[0]
	}
	return &FileSessionManager{
		sessions:     make(map[string]*Session),
		behaviors:    make(map[string]string),
		lastSumLen:   make(map[string]int),
		summaries:    make(summaryRuns),
		updatedAt:    make(map[string]time.Time),
		deletedAt:    make(map[string]time.Time),
		titles:       make(map[string]string),
		storage:      storagePath,
		SystemPrompt: sp,
	}, nil
}

// History returns the session history, injecting system prompt + behavior summary.
// On cache miss, it attempts to load from disk (storagePath/<sessionKey>.json).
// A file that cannot be read or decoded is an error, not an empty session:
// the next save would write the new turn over the stored conversation.
func (sm *FileSessionManager) History(_ context.Context, sessionKey string) ([]Message, error) {
	// Take the slice header under the lock: writers replace Messages (never
	// edit it in place) while holding it.
	sm.mu.RLock()
	session, ok := sm.sessions[sessionKey]
	var cachedMsgs []Message
	if ok {
		cachedMsgs = session.Messages
	}
	behavior := sm.behaviors[sessionKey]
	sm.mu.RUnlock()

	systemPrompt := composeSystemPrompt(sm.SystemPrompt, sm.PromptVersion, behavior)

	if ok {
		result := withSystemPrompt(cachedMsgs, systemPrompt)
		return result, nil
	}

	if sm.storage == "" {
		return []Message{{Role: "system", Content: systemPrompt}}, nil
	}

	// Hold the key's file lock from the read to the install (file lock, then
	// sm.mu, as in persist and Delete), so a Delete cannot land in between
	// and have this load bring the deleted session back.
	fl := sm.fileLock(sessionKey)
	fl.Lock()
	defer fl.Unlock()
	stored, err := sm.readFile(sessionKey)
	if errors.Is(err, fs.ErrNotExist) {
		return []Message{{Role: "system", Content: systemPrompt}}, nil
	}
	if err != nil {
		return nil, err
	}

	// Install the loaded state only if no entry appeared while the file was
	// read: a concurrent load or first write got there first, and the file
	// may already be older than it.
	sm.mu.Lock()
	cached, raced := sm.sessions[sessionKey]
	if !raced {
		cached = &stored.Session
		sm.sessions[sessionKey] = cached
		if stored.Behavior != "" {
			sm.behaviors[sessionKey] = stored.Behavior
		}
		if stored.Summarized > 0 {
			sm.lastSumLen[sessionKey] = stored.Summarized
		}
		if !stored.UpdatedAt.IsZero() {
			sm.updatedAt[sessionKey] = stored.UpdatedAt
		}
		if stored.DeletedAt != nil && !stored.DeletedAt.IsZero() {
			sm.deletedAt[sessionKey] = *stored.DeletedAt
		}
		if stored.Title != "" {
			sm.titles[sessionKey] = stored.Title
		}
	}
	systemPrompt = composeSystemPrompt(sm.SystemPrompt, sm.PromptVersion, sm.behaviors[sessionKey])
	result := withSystemPrompt(cached.Messages, systemPrompt)
	sm.mu.Unlock()

	return result, nil
}

// SaveHistory atomically updates the in-memory cache and persists the wrapper
// to disk. Combines what used to be SetHistory + Save into a single atomic
// operation. Triggers background summarization when configured.
func (sm *FileSessionManager) SaveHistory(ctx context.Context, sessionKey string, msgs []Message) error {
	if err := sm.loadIfMissing(ctx, sessionKey); err != nil {
		return err
	}
	sm.mu.Lock()
	session, ok := sm.sessions[sessionKey]
	if !ok {
		session = &Session{Key: sessionKey}
		sm.sessions[sessionKey] = session
	}
	messages := make([]Message, len(msgs))
	copy(messages, msgs)
	session.Messages = messages
	sm.updatedAt[sessionKey] = time.Now()
	var run *summaryRun
	if sm.SummaryProvider != nil {
		counted := countAfterSave(sm.lastSumLen[sessionKey], len(messages))
		sm.lastSumLen[sessionKey] = counted
		run = sm.summaries.begin(sessionKey, messages, counted, sm.behaviors[sessionKey])
	}
	sm.mu.Unlock()
	if run != nil {
		go sm.summarize(sessionKey, run)
	}
	return sm.persist(ctx, sessionKey)
}

// summarize runs one background summary and writes its profile, unless the
// session was deleted or its profile replaced meanwhile. The messages count
// as read either way: a failing model is asked again after the next batch,
// not on every save.
func (sm *FileSessionManager) summarize(sessionKey string, run *summaryRun) {
	updated, err := summarize(sm.SummaryProvider, run.msgs, run.previous)
	sm.mu.Lock()
	if sm.summaries[sessionKey] != run {
		sm.mu.Unlock()
		return
	}
	if session, ok := sm.sessions[sessionKey]; ok {
		sm.lastSumLen[sessionKey] = countAfterSave(run.upTo, len(session.Messages))
	}
	if err == nil && sm.behaviors[sessionKey] == run.previous {
		sm.behaviors[sessionKey] = updated
	}
	sm.mu.Unlock()
	// A Delete landing here leaves persist nothing to write.
	err = errors.Join(err, sm.persist(context.Background(), sessionKey))
	sm.mu.Lock()
	sm.summaries.end(sessionKey, run)
	sm.mu.Unlock()
	logSummary(sessionKey, err)
}

// loadIfMissing reads sessionKey's file into the cache when it is not
// cached (after a restart, say), so a write keeps the stored tasks, title,
// behavior and tombstone instead of starting from an empty session. It fails
// when the file exists but cannot be loaded, so the write must not go ahead.
func (sm *FileSessionManager) loadIfMissing(ctx context.Context, sessionKey string) error {
	sm.mu.RLock()
	_, ok := sm.sessions[sessionKey]
	sm.mu.RUnlock()
	if ok {
		return nil
	}
	_, err := sm.History(ctx, sessionKey)
	return err
}

// sessionPath returns the file holding sessionKey. Keys often come from
// request parameters, so a key that leaves the storage directory, or that
// spells another key's path ("x/../bob"), is refused.
func (sm *FileSessionManager) sessionPath(sessionKey string) (string, error) {
	name := filepath.FromSlash(sessionKey + ".json")
	if !filepath.IsLocal(name) || filepath.Clean(name) != name {
		return "", fmt.Errorf("history: invalid session key %q: not a plain file name", sessionKey)
	}
	return filepath.Join(sm.storage, name), nil
}

// readFile loads and decodes sessionKey's file.
func (sm *FileSessionManager) readFile(sessionKey string) (fileSessionWrapper, error) {
	path, err := sm.sessionPath(sessionKey)
	if err != nil {
		return fileSessionWrapper{}, err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fileSessionWrapper{}, fmt.Errorf("history: read session %q: %w", sessionKey, err)
	}
	stored, err := decodeSessionFile(data)
	if err != nil {
		return fileSessionWrapper{}, fmt.Errorf("history: decode session %q: %w", sessionKey, err)
	}
	if k := stored.Session.Key; k != sessionKey && strings.EqualFold(k, sessionKey) {
		return fileSessionWrapper{}, fmt.Errorf("history: session %q: %w %q", sessionKey, errKeyCollision, k)
	}
	return stored, nil
}

// errKeyCollision reports two keys differing only in case on a file system
// that ignores it (the default on macOS and Windows).
var errKeyCollision = errors.New("file belongs to session")

// decodeSessionFile decodes a session file: the wrapper, or the bare Session
// that older versions wrote. Any other JSON is an error, so a file that is
// not a session is never overwritten as if it were an empty one.
func decodeSessionFile(data []byte) (fileSessionWrapper, error) {
	var probe struct {
		Session  json.RawMessage `json:"session"`
		Key      json.RawMessage `json:"key"`
		Messages json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(data, &probe); err != nil {
		return fileSessionWrapper{}, err
	}
	var stored fileSessionWrapper
	switch {
	case probe.Session != nil:
		return stored, json.Unmarshal(data, &stored)
	case probe.Key != nil || probe.Messages != nil:
		return stored, json.Unmarshal(data, &stored.Session)
	default:
		return stored, errors.New("not a session file")
	}
}

// AsyncTasks returns a copy of the background tasks parked on sessionKey.
// Lazy-loads from disk via History when the session is not cached.
func (sm *FileSessionManager) AsyncTasks(ctx context.Context, sessionKey string) (map[string]AsyncTask, error) {
	sm.mu.RLock()
	session, ok := sm.sessions[sessionKey]
	sm.mu.RUnlock()

	if !ok {
		if _, err := sm.History(ctx, sessionKey); err != nil {
			return nil, err
		}
		sm.mu.RLock()
		session, ok = sm.sessions[sessionKey]
		sm.mu.RUnlock()
	}

	// Copy under the lock: SaveAsyncTasks and FinishAsyncTask replace the
	// map while holding it.
	sm.mu.RLock()
	var cp map[string]AsyncTask
	if ok && session != nil && session.AsyncTasks != nil {
		cp = maps.Clone(session.AsyncTasks)
	}
	sm.mu.RUnlock()
	if cp != nil {
		return cp, nil
	}
	return map[string]AsyncTask{}, nil
}

// SaveAsyncTasks atomically updates the in-memory cache and persists the
// wrapper to disk.
func (sm *FileSessionManager) SaveAsyncTasks(ctx context.Context, sessionKey string, tasks map[string]AsyncTask) error {
	if err := sm.loadIfMissing(ctx, sessionKey); err != nil {
		return err
	}
	sm.mu.Lock()
	session, ok := sm.sessions[sessionKey]
	if !ok {
		session = &Session{Key: sessionKey}
		sm.sessions[sessionKey] = session
	}
	cp := make(map[string]AsyncTask, len(tasks))
	for k, v := range tasks {
		cp[k] = v
	}
	session.AsyncTasks = cp
	sm.mu.Unlock()
	return sm.persist(ctx, sessionKey)
}

// FinishAsyncTask stores task only when sessionKey currently holds a task
// with the same TaskID, then persists. It never creates a session: a
// Delete that lands before the write leaves nothing to write.
func (sm *FileSessionManager) FinishAsyncTask(ctx context.Context, sessionKey string, task AsyncTask) (bool, error) {
	if _, err := sm.AsyncTasks(ctx, sessionKey); err != nil {
		return false, err
	}
	sm.mu.Lock()
	session, ok := sm.sessions[sessionKey]
	if !ok || session == nil {
		sm.mu.Unlock()
		return false, nil
	}
	if _, has := session.AsyncTasks[task.TaskID]; !has {
		sm.mu.Unlock()
		return false, nil
	}
	session.AsyncTasks[task.TaskID] = task
	sm.mu.Unlock()
	return true, sm.persist(ctx, sessionKey)
}

// UpdateBehaviorSummary replaces the session's behavior profile and writes
// it to disk. No-op for a session that does not exist.
func (sm *FileSessionManager) UpdateBehaviorSummary(sessionKey string, newSummary string) error {
	ctx := context.Background()
	if err := sm.loadIfMissing(ctx, sessionKey); err != nil {
		return err
	}
	sm.mu.Lock()
	_, ok := sm.sessions[sessionKey]
	if ok {
		sm.behaviors[sessionKey] = newSummary
	}
	sm.mu.Unlock()
	if !ok {
		return nil
	}
	return sm.persist(ctx, sessionKey)
}

// Fork creates a new session whose message history is a copy of the first
// atIndex messages from sessionKey. The copy is persisted to disk (when a
// storage path is configured). See SessionManager.Fork for full semantics.
func (sm *FileSessionManager) Fork(ctx context.Context, sessionKey string, atIndex int) (string, error) {
	if atIndex < 0 {
		return "", fmt.Errorf("history: fork atIndex must be >= 0, got %d", atIndex)
	}

	if err := sm.loadIfMissing(ctx, sessionKey); err != nil {
		return "", err
	}

	sm.mu.Lock()
	src, ok := sm.sessions[sessionKey]
	if !ok {
		sm.mu.Unlock()
		return "", fmt.Errorf("history: fork source session %q not found", sessionKey)
	}

	msgs := forkMessages(src.Messages, sm.SystemPrompt, sm.PromptVersion, sm.behaviors[sessionKey], atIndex)

	newKey, err := newForkKey(sessionKey)
	if err != nil {
		sm.mu.Unlock()
		return "", err
	}

	sm.sessions[newKey] = &Session{Key: newKey, Messages: msgs}

	if behavior, ok := sm.behaviors[sessionKey]; ok && behavior != "" {
		sm.behaviors[newKey] = behavior
		sm.lastSumLen[newKey] = countAfterSave(sm.lastSumLen[sessionKey], len(msgs))
	}
	sm.mu.Unlock()

	if err := sm.persist(ctx, newKey); err != nil {
		return "", fmt.Errorf("history: fork persist %q: %w", newKey, err)
	}
	return newKey, nil
}

// Delete removes the session from the in-memory cache and deletes the backing
// JSON file (if configured). Deleting a non-existent session is a no-op.
func (sm *FileSessionManager) Delete(_ context.Context, sessionKey string) error {
	fl := sm.fileLock(sessionKey)
	fl.Lock()
	defer fl.Unlock()
	sm.mu.Lock()
	sm.purgeKeyLocked(sessionKey)
	sm.mu.Unlock()

	if sm.storage == "" {
		return nil
	}
	path, err := sm.sessionPath(sessionKey)
	if err != nil {
		return err
	}
	// A corrupt file may be deleted; another key's file may not.
	if _, err := sm.readFile(sessionKey); errors.Is(err, errKeyCollision) {
		return err
	}
	err = os.Remove(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("history: delete session %q: %w", sessionKey, err)
	}
	return nil
}

// purgeKeyLocked drops every map entry tied to sessionKey. Caller holds sm.mu (write).
func (sm *FileSessionManager) purgeKeyLocked(sessionKey string) {
	delete(sm.sessions, sessionKey)
	delete(sm.behaviors, sessionKey)
	delete(sm.lastSumLen, sessionKey)
	delete(sm.summaries, sessionKey)
	delete(sm.updatedAt, sessionKey)
	delete(sm.deletedAt, sessionKey)
	delete(sm.titles, sessionKey)
}

// SetTitle implements agent.SessionTitler. The title is persisted to the
// session's JSON sidecar so it survives process restarts. Empty title
// clears any previously-recorded label. Setting a title before
// SaveHistory creates only the in-memory entry; once a session is
// persisted the title is folded in on every persist via the wrapper.
func (sm *FileSessionManager) SetTitle(ctx context.Context, sessionKey string, title string) error {
	// Lazy-load the session so a setter call against an on-disk session
	// (no live cache entry yet, e.g. after process restart) still writes
	// the updated title back to the sidecar instead of silently no-op'ing.
	if err := sm.loadIfMissing(ctx, sessionKey); err != nil {
		return err
	}

	sm.mu.Lock()
	if title == "" {
		delete(sm.titles, sessionKey)
	} else {
		sm.titles[sessionKey] = title
	}
	_, hasSession := sm.sessions[sessionKey]
	sm.mu.Unlock()
	if !hasSession {
		// No session row exists yet — title is held in memory and will
		// be folded into the wrapper when SaveHistory fires for the
		// first time. Skip the persist to avoid creating an empty sidecar.
		return nil
	}
	return sm.persist(ctx, sessionKey)
}

// Query lists sessions stored on disk under storagePath. Result includes
// in-memory sessions that have not been persisted yet. See
// SessionManager.Query for full semantics. Linear in session count — for
// products with tens of thousands of sessions, prefer the MySQL backend.
func (sm *FileSessionManager) Query(_ context.Context, prefix string, opts SessionQueryOpts) ([]SessionMeta, error) {
	seen := make(map[string]bool)
	out := make([]SessionMeta, 0, 16)

	add := func(meta SessionMeta) {
		if meta.DeletedAt != nil && !opts.IncludeDeleted {
			return
		}
		out = append(out, meta)
		seen[meta.Key] = true
	}

	sm.mu.RLock()
	for key, sess := range sm.sessions {
		if prefix != "" && !strings.HasPrefix(key, prefix) {
			continue
		}
		var deleted *time.Time
		if dt, ok := sm.deletedAt[key]; ok && !dt.IsZero() {
			d := dt
			deleted = &d
		}
		add(SessionMeta{
			Key:          key,
			UpdatedAt:    sm.updatedAt[key],
			MessageCount: len(sess.Messages),
			Title:        sm.titles[key],
			DeletedAt:    deleted,
		})
	}
	sm.mu.RUnlock()

	if sm.storage != "" {
		entries, err := os.ReadDir(sm.storage)
		if err != nil {
			return nil, fmt.Errorf("history: query: read storage dir: %w", err)
		}
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			name := e.Name()
			key, ok := strings.CutSuffix(name, ".json")
			if !ok {
				continue
			}
			if seen[key] {
				continue
			}
			if prefix != "" && !strings.HasPrefix(key, prefix) {
				continue
			}
			meta, err := sm.readMetaFromDisk(key)
			if err != nil {
				log.Printf("[FileSessionManager] query: skip %s: %v", key, err)
				continue
			}
			add(meta)
		}
	}

	sortSessionMeta(out, opts.OrderBy)
	if opts.Offset > 0 {
		if opts.Offset >= len(out) {
			return []SessionMeta{}, nil
		}
		out = out[opts.Offset:]
	}
	if opts.Limit > 0 && opts.Limit < len(out) {
		out = out[:opts.Limit]
	}
	return out, nil
}

// readMetaFromDisk parses a session file just enough to populate SessionMeta.
func (sm *FileSessionManager) readMetaFromDisk(sessionKey string) (SessionMeta, error) {
	stored, err := sm.readFile(sessionKey)
	if err != nil {
		return SessionMeta{}, err
	}
	meta := SessionMeta{
		Key:          sessionKey,
		UpdatedAt:    stored.UpdatedAt,
		MessageCount: len(stored.Session.Messages),
		Title:        stored.Title,
	}
	if stored.DeletedAt != nil && !stored.DeletedAt.IsZero() {
		dt := *stored.DeletedAt
		meta.DeletedAt = &dt
	}
	return meta, nil
}

// SoftDelete tombstones the session in-memory and persists the wrapper.
func (sm *FileSessionManager) SoftDelete(ctx context.Context, sessionKey string) error {
	// Ensure cache is populated so Save has something to persist.
	if err := sm.loadIfMissing(ctx, sessionKey); err != nil {
		return err
	}
	sm.mu.Lock()
	if _, ok := sm.sessions[sessionKey]; !ok {
		sm.mu.Unlock()
		return nil
	}
	if !sm.deletedAt[sessionKey].IsZero() {
		sm.mu.Unlock()
		return nil
	}
	sm.deletedAt[sessionKey] = time.Now()
	sm.mu.Unlock()
	return sm.persist(ctx, sessionKey)
}

// Restore clears the tombstone in-memory and persists the wrapper.
func (sm *FileSessionManager) Restore(ctx context.Context, sessionKey string) error {
	if err := sm.loadIfMissing(ctx, sessionKey); err != nil {
		return err
	}
	sm.mu.Lock()
	if _, ok := sm.sessions[sessionKey]; !ok {
		sm.mu.Unlock()
		return nil
	}
	delete(sm.deletedAt, sessionKey)
	sm.mu.Unlock()
	return sm.persist(ctx, sessionKey)
}

// PurgeDeletedBefore hard-deletes every soft-deleted session whose
// DeletedAt is strictly older than `before`.
func (sm *FileSessionManager) PurgeDeletedBefore(ctx context.Context, before time.Time) (int, error) {
	metas, err := sm.Query(ctx, "", SessionQueryOpts{IncludeDeleted: true})
	if err != nil {
		return 0, err
	}
	purged := 0
	for _, m := range metas {
		if m.DeletedAt == nil || !m.DeletedAt.Before(before) {
			continue
		}
		if err := sm.Delete(ctx, m.Key); err != nil {
			return purged, err
		}
		purged++
	}
	return purged, nil
}

// persist writes the in-memory wrapper to disk. Internal helper invoked by
// every write — the SessionManager interface has no standalone Save.
//
// The key's file lock is held from the snapshot to the rename: a Delete
// either lands first (the cache entry is gone and nothing is written) or
// waits for the rename and then removes the file.
func (sm *FileSessionManager) persist(_ context.Context, sessionKey string) error {
	fl := sm.fileLock(sessionKey)
	fl.Lock()
	defer fl.Unlock()
	sm.mu.Lock()
	session, ok := sm.sessions[sessionKey]
	if !ok {
		sm.mu.Unlock()
		return nil
	}
	snapshot := Session{Key: session.Key, Messages: session.Messages, AsyncTasks: maps.Clone(session.AsyncTasks)}
	behavior := sm.behaviors[sessionKey]
	summarized := sm.lastSumLen[sessionKey]
	sm.mu.Unlock()

	if sm.storage == "" {
		return nil
	}
	path, err := sm.sessionPath(sessionKey)
	if err != nil {
		return err
	}

	sm.mu.RLock()
	updatedAt := sm.updatedAt[sessionKey]
	deletedAt := sm.deletedAt[sessionKey]
	title := sm.titles[sessionKey]
	sm.mu.RUnlock()
	if updatedAt.IsZero() {
		updatedAt = time.Now()
	}
	stored := fileSessionWrapper{Session: snapshot, Behavior: behavior, Summarized: summarized, UpdatedAt: updatedAt, Title: title}
	if !deletedAt.IsZero() {
		dt := deletedAt
		stored.DeletedAt = &dt
	}

	data, err := json.MarshalIndent(stored, "", "  ")
	if err != nil {
		return err
	}

	tmpFile, err := os.CreateTemp(sm.storage, "session-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmpFile.Name()

	if _, err := tmpFile.Write(data); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmpFile.Sync(); err != nil {
		tmpFile.Close()
		os.Remove(tmpPath)
		return err
	}
	if err := tmpFile.Close(); err != nil {
		os.Remove(tmpPath)
		return err
	}

	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		return err
	}
	return nil
}
