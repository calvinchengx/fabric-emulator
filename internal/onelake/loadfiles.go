package onelake

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/calvinchengx/fabric-emulator/internal/store"
)

// LoadFiles reads what a Lakehouse Load Table request names: one file, or the
// files of a folder that want accepts, in path order and under the paths the
// lakehouse knows them by. Shortcuts are followed on the terms a data-plane read
// has: Contributor on a OneLake target's workspace, the connection's credential
// for an external one. refusal says why nothing can be loaded, and err is the
// emulator's own failure.
// A target reached through further shortcuts is followed, as on the data plane.
func (s *Service) LoadFiles(itemID, rel string, folder, recursive bool, principalID string, want func(string) bool) (files []*store.OneLakePath, refusal string, err error) {
	if !folder {
		p, derr := s.resolveRead(itemID, rel, principalID)
		if derr != nil {
			if derr.code == "PathNotFound" {
				return nil, "there is no file at " + rel, nil
			}
			return nil, refusalFor(rel, derr), internalError(derr)
		}
		if p.IsDir {
			return nil, rel + " is a folder, and pathType is File", nil
		}
		out := *p
		out.RelPath = rel
		return []*store.OneLakePath{&out}, "", nil
	}

	sc, remainder, err := s.Store.ShortcutFor(itemID, rel)
	if err != nil {
		return nil, "", err
	}
	if sc != nil {
		files, refusal, err = s.shortcutFiles(sc, remainder, rel, recursive, principalID, store.OneShortcut, want)
	} else {
		files, refusal, err = s.folderFiles(itemID, rel, recursive, principalID, store.ShortcutHops{}, want)
	}
	if refusal != "" || err != nil {
		return nil, refusal, err
	}
	slices.SortFunc(files, func(a, b *store.OneLakePath) int { return strings.Compare(a.RelPath, b.RelPath) })
	return files, "", nil
}

// folderFiles lists a folder of an item. A recursive listing also takes in the
// shortcuts lying under the folder, which are folders of it to a client. hops
// is how many shortcuts were traversed to reach the folder.
func (s *Service) folderFiles(itemID, rel string, recursive bool, principalID string, hops store.ShortcutHops, want func(string) bool) ([]*store.OneLakePath, string, error) {
	entries, err := s.Store.ListOneLakePaths(itemID, rel, recursive)
	if err != nil {
		return nil, "", err
	}
	var files []*store.OneLakePath
	for _, e := range entries {
		if !e.IsDir && want(e.RelPath) {
			files = append(files, e)
		}
	}
	if !recursive {
		return files, "", nil
	}
	shortcuts, err := s.Store.ListShortcuts(itemID)
	if err != nil {
		return nil, "", err
	}
	under := rel + "/"
	if rel == "" {
		under = "" // the item root, which a shortcut may target
	}
	for _, sc := range shortcuts {
		at := joinPath(sc.Path, sc.Name)
		if !strings.HasPrefix(at, under) {
			continue
		}
		// Lying under the folder is not a direct link, but it is one more
		// shortcut in the path, which is what ends a loop between folders.
		next := hops
		next.Shortcuts++
		if next.Shortcuts > store.MaxShortcutsInPath {
			return nil, fmt.Sprintf("%s: the folder goes through more than %d shortcuts in one path", at, store.MaxShortcutsInPath), nil
		}
		more, refusal, err := s.shortcutFiles(sc, "", at, true, principalID, next, want)
		if refusal != "" || err != nil {
			return nil, refusal, err
		}
		files = append(files, more...)
	}
	return files, "", nil
}

// shortcutFiles lists the folder at remainder under a shortcut, which the
// caller knows as rel.
func (s *Service) shortcutFiles(sc *store.Shortcut, remainder, rel string, recursive bool, principalID string, hops store.ShortcutHops, want func(string) bool) ([]*store.OneLakePath, string, error) {
	end, derr := s.followShortcuts(sc, remainder, principalID, hops)
	if derr != nil {
		return nil, refusalFor(rel, derr), internalError(derr)
	}
	if end.External != nil {
		return s.externalFiles(end.External, end.Remainder, rel, recursive, want)
	}
	found, refusal, err := s.folderFiles(end.ItemID, end.Path, recursive, principalID, end.Hops, want)
	if refusal != "" || err != nil {
		return nil, refusal, err
	}
	var files []*store.OneLakePath
	for _, e := range found {
		out := *e
		out.RelPath = joinPath(rel, strings.TrimPrefix(e.RelPath, end.Path+"/"))
		files = append(files, &out)
	}
	return files, "", nil
}

// externalFiles lists the files of a folder in someone else's storage, down the
// whole tree when recursive. A listing longer than one page is refused by
// listExternal, so part of a folder is never taken for all of it.
func (s *Service) externalFiles(sc *store.Shortcut, remainder, rel string, recursive bool, want func(string) bool) ([]*store.OneLakePath, string, error) {
	prefix := joinPath(joinPath(sc.TargetPath, sc.TargetTable), remainder)
	if prefix != "" {
		prefix += "/"
	}
	names, err := s.listExternal(sc, prefix, recursive)
	if err != nil {
		return nil, fmt.Sprintf("%s: %v", rel, err), nil
	}
	// A storage account with a hierarchical namespace lists a folder as a blob
	// of its own, and Spark names its output folders like files ("out.csv/").
	folders := map[string]bool{}
	for _, n := range names {
		for i := strings.LastIndexByte(n, '/'); i > 0; i = strings.LastIndexByte(n[:i], '/') {
			folders[n[:i]] = true
		}
	}
	var files []*store.OneLakePath
	for _, n := range names {
		base := strings.TrimPrefix(n, prefix)
		if base == "" || strings.HasSuffix(base, "/") || folders[n] || !want(base) {
			continue
		}
		if !recursive && strings.Contains(base, "/") {
			continue // List Blobs is not delimited, so it answers with the tree
		}
		// A key is the target's to choose. One with dot segments would resolve
		// outside the shortcut when put in a URL, under its credential.
		if path.Clean("/"+base) != "/"+base {
			return nil, fmt.Sprintf("%s: the target lists %q, which is not a plain path", rel, n), nil
		}
		p, derr := s.resolveExternal(sc, joinPath(remainder, base))
		if derr != nil {
			return nil, refusalFor(joinPath(rel, base), derr), internalError(derr)
		}
		out := *p
		out.RelPath = joinPath(rel, base)
		files = append(files, &out)
	}
	return files, "", nil
}

func refusalFor(rel string, derr *dfsError) string {
	if derr.code == "InternalError" {
		return ""
	}
	return rel + ": " + derr.msg
}

func internalError(derr *dfsError) error {
	if derr.code != "InternalError" {
		return nil
	}
	return fmt.Errorf("%s", derr.msg)
}
