package onelake

import (
	"fmt"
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
//
// One level of shortcut is followed: a target that is itself reached through
// another shortcut reads as dangling, as it does on the data plane.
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
		files, refusal, err = s.shortcutFiles(sc, remainder, rel, recursive, principalID, want)
	} else {
		files, refusal, err = s.folderFiles(itemID, rel, recursive, principalID, want)
	}
	if refusal != "" || err != nil {
		return nil, refusal, err
	}
	slices.SortFunc(files, func(a, b *store.OneLakePath) int { return strings.Compare(a.RelPath, b.RelPath) })
	return files, "", nil
}

// folderFiles lists a folder of the item itself. A recursive listing also takes
// in the shortcuts lying under the folder, which are folders of it to a client.
func (s *Service) folderFiles(itemID, rel string, recursive bool, principalID string, want func(string) bool) ([]*store.OneLakePath, string, error) {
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
	for _, sc := range shortcuts {
		at := joinPath(sc.Path, sc.Name)
		if !strings.HasPrefix(at, rel+"/") {
			continue
		}
		more, refusal, err := s.shortcutFiles(sc, "", at, true, principalID, want)
		if refusal != "" || err != nil {
			return nil, refusal, err
		}
		files = append(files, more...)
	}
	return files, "", nil
}

// shortcutFiles lists the folder at remainder under a shortcut, which the item
// knows as rel.
func (s *Service) shortcutFiles(sc *store.Shortcut, remainder, rel string, recursive bool, principalID string, want func(string) bool) ([]*store.OneLakePath, string, error) {
	if sc.IsExternalTarget() {
		return s.externalFiles(sc, remainder, rel, recursive, want)
	}
	if derr := s.authorizeShortcut(sc, principalID); derr != nil {
		return nil, refusalFor(rel, derr), internalError(derr)
	}
	target := joinPath(sc.TargetPath, remainder)
	entries, err := s.Store.ListOneLakePaths(sc.TargetItem, target, recursive)
	if err != nil {
		return nil, "", err
	}
	var files []*store.OneLakePath
	for _, e := range entries {
		if e.IsDir || !want(e.RelPath) {
			continue
		}
		out := *e
		out.RelPath = joinPath(rel, strings.TrimPrefix(e.RelPath, target+"/"))
		files = append(files, &out)
	}
	return files, "", nil
}

// externalFiles lists the immediate files of a folder in someone else's storage.
// A recursive listing is refused: the S3 listing this makes is delimited, so
// taking it for the whole tree would load part of the data and report success.
func (s *Service) externalFiles(sc *store.Shortcut, remainder, rel string, recursive bool, want func(string) bool) ([]*store.OneLakePath, string, error) {
	if recursive {
		return nil, rel + " reaches an external shortcut, and a recursive load of one is not implemented", nil
	}
	prefix := joinPath(joinPath(sc.TargetPath, sc.TargetTable), remainder)
	if prefix != "" {
		prefix += "/"
	}
	names, err := s.listExternal(sc, prefix)
	if err != nil {
		return nil, fmt.Sprintf("%s: %v", rel, err), nil
	}
	var files []*store.OneLakePath
	for _, n := range names {
		base := strings.TrimPrefix(n, prefix)
		if base == "" || strings.Contains(base, "/") || !want(base) {
			continue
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
