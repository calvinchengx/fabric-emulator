package store

import (
	"database/sql"
	"errors"
	"strings"
)

// OneLakePath is a file or directory within an item's OneLake storage.
type OneLakePath struct {
	WorkspaceID string
	ItemID      string
	RelPath     string // within the item, e.g. Files/raw/a.txt
	IsDir       bool
	Content     []byte
	CreatedAt   int64
	ETag        string
	ModifiedAt  int64
}

// ErrPathExists is returned by conditional creates (If-None-Match: *) when
// the path already exists — the put-if-absent primitive Delta's commit
// protocol relies on for _delta_log atomicity.
var ErrPathExists = errors.New("path already exists")

// newETag stamps a fresh opaque ETag.
func newETag() string { return `"` + NewID() + `"` }

// CreateOneLakePath creates or overwrites a file/directory. When ifNoneMatch
// is true the create is conditional: an existing path is ErrPathExists and
// nothing is written. Parent directories are implicit, like ADLS.
func (s *Store) CreateOneLakePath(p *OneLakePath, ifNoneMatch bool) error {
	return s.CreateOneLakePathAs(Attribution{}, p, ifNoneMatch)
}

// CreateOneLakePathAs is CreateOneLakePath for a caller that knows which unit
// of work is doing the writing, so the flow event can say so.
//
// A sibling rather than a `context.Context` threaded through every caller:
// CreateOneLakePath is called from the DFS and Blob handlers, git, deployment,
// the mirror and the Delta writer, and only a few of those know anything worth
// reporting. Explicit at the sites that do, untouched everywhere else.
func (s *Store) CreateOneLakePathAs(attr Attribution, p *OneLakePath, ifNoneMatch bool) error {
	p.CreatedAt = s.Now()
	p.ModifiedAt = p.CreatedAt
	p.ETag = newETag()
	if ifNoneMatch {
		res, err := s.db.Exec(`
INSERT INTO onelake_paths (workspace_id, item_id, rel_path, is_dir, content, created_at, etag, modified_at)
VALUES (?,?,?,?,?,?,?,?)
ON CONFLICT(item_id, rel_path) DO NOTHING`,
			p.WorkspaceID, p.ItemID, p.RelPath, p.IsDir, p.Content, p.CreatedAt, p.ETag, p.ModifiedAt)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrPathExists
		}
		s.emitFileEvent(EventFileCreated, p.WorkspaceID, p.ItemID, eventPath(p), attr)
		return nil
	}
	_, err := s.db.Exec(`
INSERT INTO onelake_paths (workspace_id, item_id, rel_path, is_dir, content, created_at, etag, modified_at)
VALUES (?,?,?,?,?,?,?,?)
ON CONFLICT(item_id, rel_path) DO UPDATE SET
	is_dir = excluded.is_dir, content = excluded.content,
	etag = excluded.etag, modified_at = excluded.modified_at`,
		p.WorkspaceID, p.ItemID, p.RelPath, p.IsDir, p.Content, p.CreatedAt, p.ETag, p.ModifiedAt)
	if err == nil {
		s.emitFileEvent(EventFileCreated, p.WorkspaceID, p.ItemID, eventPath(p), attr)
	}
	return err
}

// eventPath is the path a file event carries — empty when this write is not
// the arrival of data, so nothing downstream reacts to it.
//
// Two cases are not arrivals. A **directory** is obvious. Less obvious: a
// **zero-length file**, which is how the ADLS protocol *starts* a write —
// create the path, append the bytes, flush. Firing there would mean a Reflex
// trigger ran, and a flow event claimed a table landed, while the file was
// still empty. Azure's own ADLS Gen2 does the same thing: it raises
// BlobCreated on FlushWithClose, not on the create. The DFS handler emits the
// real event at flush (see EmitFileWritten).
func eventPath(p *OneLakePath) string {
	if p.IsDir || len(p.Content) == 0 {
		return ""
	}
	return p.RelPath
}

// GetOneLakePath fetches one path.
func (s *Store) GetOneLakePath(itemID, relPath string) (*OneLakePath, error) {
	p := &OneLakePath{}
	err := s.db.QueryRow(`
SELECT workspace_id, item_id, rel_path, is_dir, content, created_at, etag, modified_at
FROM onelake_paths WHERE item_id = ? AND rel_path = ?`, itemID, relPath).
		Scan(&p.WorkspaceID, &p.ItemID, &p.RelPath, &p.IsDir, &p.Content, &p.CreatedAt, &p.ETag, &p.ModifiedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return p, err
}

// AppendOneLakePath appends data at position (must equal the current length,
// as in ADLS). Returns the new length.
// The read and the write are ONE transaction. Split, they were a lost update:
// two appends at the same offset both read length N, both passed the position
// check, and the second UPDATE overwrote the first — one client's bytes gone
// with no error on either side. The single connection serializes each
// STATEMENT, not the pair, so the gap was real.
//
// RenameOneLakePath already wraps its mutations this way; this brings append to
// the same standard.
func (s *Store) AppendOneLakePath(itemID, relPath string, position int64, data []byte) (int64, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	var content []byte
	var isDir bool
	err = tx.QueryRow(`SELECT content, is_dir FROM onelake_paths WHERE item_id = ? AND rel_path = ?`,
		itemID, relPath).Scan(&content, &isDir)
	if err == sql.ErrNoRows {
		return 0, ErrNotFound
	}
	if err != nil {
		return 0, err
	}
	if isDir {
		return 0, errors.New("cannot append to a directory")
	}
	if position != int64(len(content)) {
		return 0, errors.New("invalid append position")
	}
	content = append(content, data...)
	if _, err := tx.Exec(`UPDATE onelake_paths SET content = ?, etag = ?, modified_at = ? WHERE item_id = ? AND rel_path = ?`,
		content, newETag(), s.Now(), itemID, relPath); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return int64(len(content)), nil
}

// inSubtree matches a path and everything below it, taking one argument three
// times. It compares bytes: LIKE would read `_` and `%` as wildcards and ignore
// case. "0" is the byte after "/".
const inSubtree = `(rel_path = ? OR (rel_path > ? || '/' AND rel_path < ? || '0'))`

// RenameOneLakePath moves a file, or a directory and its subtree, within an
// item (the DFS x-ms-rename-source operation; Hadoop committers depend on
// it). Destination paths are overwritten.
func (s *Store) RenameOneLakePath(itemID, src, dst string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// The source may be an explicit path or an implicit prefix (a directory
	// with no row of its own); either must cover at least one stored path.
	//
	// Counted INSIDE the transaction. Outside it, a concurrent delete between the
	// count and the UPDATE produced a committed "success" that moved nothing —
	// the caller was told the rename happened and no rows had changed.
	var n int
	if err := tx.QueryRow(
		`SELECT COUNT(*) FROM onelake_paths WHERE item_id = ? AND `+inSubtree,
		itemID, src, src, src).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	now, etag := s.Now(), newETag()
	// Overwrite any existing destination subtree, then move.
	if _, err := tx.Exec(`
DELETE FROM onelake_paths WHERE item_id = ? AND `+inSubtree,
		itemID, dst, dst, dst); err != nil {
		return err
	}
	if _, err := tx.Exec(`
UPDATE onelake_paths SET rel_path = ? || substr(rel_path, ?), etag = ?, modified_at = ?
WHERE item_id = ? AND `+inSubtree,
		dst, len(src)+1, etag, now, itemID, src, src, src); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if p, err := s.GetOneLakePath(itemID, dst); err == nil {
		s.emitFileEvent(EventFileRenamed, p.WorkspaceID, itemID, eventPath(p), Attribution{})
	}
	return nil
}

// HasOneLakeDescendants reports whether any path lies under dir.
func (s *Store) HasOneLakeDescendants(itemID, dir string) (bool, error) {
	var found bool
	// "0" is the byte after "/", so the range is exactly the paths below dir.
	err := s.db.QueryRow(`SELECT EXISTS (SELECT 1 FROM onelake_paths WHERE item_id = ? AND rel_path > ? AND rel_path < ?)`,
		itemID, dir+"/", dir+"0").Scan(&found)
	return found, err
}

// ListOneLakePaths returns paths under prefix ("" = whole item). Non-recursive
// listings collapse deeper entries to their first-level directory.
func (s *Store) ListOneLakePaths(itemID, prefix string, recursive bool) ([]*OneLakePath, error) {
	rows, err := s.db.Query(`
SELECT workspace_id, item_id, rel_path, is_dir, content, created_at, etag, modified_at
FROM onelake_paths WHERE item_id = ? ORDER BY rel_path`, itemID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	prefix = strings.TrimSuffix(prefix, "/")
	var out []*OneLakePath
	seenDirs := map[string]bool{}
	for rows.Next() {
		p := &OneLakePath{}
		if err := rows.Scan(&p.WorkspaceID, &p.ItemID, &p.RelPath, &p.IsDir, &p.Content, &p.CreatedAt, &p.ETag, &p.ModifiedAt); err != nil {
			return nil, err
		}
		rel := p.RelPath
		if prefix != "" {
			if rel == prefix || !strings.HasPrefix(rel, prefix+"/") {
				continue
			}
			rel = strings.TrimPrefix(rel, prefix+"/")
		}
		if !recursive {
			if i := strings.IndexByte(rel, '/'); i >= 0 {
				// Collapse to the first-level directory.
				dir := p.RelPath[:len(p.RelPath)-len(rel)+i]
				if seenDirs[dir] {
					continue
				}
				seenDirs[dir] = true
				out = append(out, &OneLakePath{WorkspaceID: p.WorkspaceID, ItemID: p.ItemID, RelPath: dir, IsDir: true})
				continue
			}
			if p.IsDir {
				// An explicit directory row merges with children that
				// collapse to the same first-level directory.
				if seenDirs[p.RelPath] {
					continue
				}
				seenDirs[p.RelPath] = true
			}
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// DeleteOneLakePath removes a file, or a directory and everything under it.
func (s *Store) DeleteOneLakePath(itemID, relPath string) error {
	// Read the workspace before the delete: afterwards there is nothing left
	// to attribute the event to.
	wsID := ""
	if p, err := s.GetOneLakePath(itemID, relPath); err == nil {
		wsID = p.WorkspaceID
	}
	res, err := s.db.Exec(`
DELETE FROM onelake_paths WHERE item_id = ? AND `+inSubtree,
		itemID, relPath, relPath, relPath)
	if err != nil {
		return err
	}
	if err := oneRow(res); err != nil {
		return err
	}
	s.emitFileEvent(EventFileDeleted, wsID, itemID, relPath, Attribution{})
	return nil
}

// GetWorkspaceByName resolves a workspace by display name (OneLake's
// name-addressing; GUIDs resolve via GetWorkspace).
func (s *Store) GetWorkspaceByName(name string) (*Workspace, error) {
	w := &Workspace{Type: "Workspace"}
	err := s.db.QueryRow(
		`SELECT id, display_name, description, capacity_id, created_at FROM workspaces WHERE display_name = ?`, name).
		Scan(&w.ID, &w.DisplayName, &w.Description, &w.CapacityID, &w.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return w, err
}

// GetItemByName resolves an item by display name + type (the name.Type
// OneLake addressing).
func (s *Store) GetItemByName(workspaceID, displayName, itemType string) (*Item, error) {
	it := &Item{}
	err := s.db.QueryRow(`
SELECT id, workspace_id, type, display_name, description, created_at
FROM items WHERE workspace_id = ? AND display_name = ? AND type = ? COLLATE NOCASE`,
		workspaceID, displayName, itemType).
		Scan(&it.ID, &it.WorkspaceID, &it.Type, &it.DisplayName, &it.Description, &it.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return it, err
}
