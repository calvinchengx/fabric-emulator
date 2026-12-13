package onelake

import (
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/calvinchengx/fabric-emulator/internal/store"
)

// OneLake's two documented limits on shortcuts that lead to shortcuts
// (onelake/onelake-shortcuts.md, "Limitations"): "The maximum number of direct
// shortcuts to shortcut links is 5" and "A single OneLake path supports up to
// 10 shortcuts". They also end a cycle.
const (
	maxDirectShortcutLinks = 5
	maxShortcutsInPath     = 10
)

// shortcutHops is how far a resolution has come: the shortcuts traversed, and
// how many of those links were direct, from a shortcut whose target is itself
// a shortcut or lies inside one.
type shortcutHops struct{ shortcuts, direct int }

// oneShortcut is a resolution that has just entered its first shortcut.
var oneShortcut = shortcutHops{shortcuts: 1}

// shortcutEnd is where a chain of shortcuts comes out: a remainder under an
// external shortcut's target, or a path of a OneLake item.
type shortcutEnd struct {
	external  *store.Shortcut
	remainder string
	itemID    string
	path      string
	hops      shortcutHops
}

// then counts the step from sc into next, which sc's target runs through.
func (h shortcutHops) then(sc, next *store.Shortcut) (shortcutHops, *dfsError) {
	h.shortcuts++
	at := joinPath(next.Path, next.Name)
	if sc.TargetPath == at || strings.HasPrefix(sc.TargetPath, at+"/") {
		h.direct++
	}
	var limit string
	switch {
	case h.direct > maxDirectShortcutLinks:
		limit = fmt.Sprintf("%d direct shortcut-to-shortcut links", maxDirectShortcutLinks)
	case h.shortcuts > maxShortcutsInPath:
		limit = fmt.Sprintf("%d shortcuts in one path", maxShortcutsInPath)
	default:
		return h, nil
	}
	return h, &dfsError{"ShortcutChainTooDeep", http.StatusBadRequest, "The path goes through more than " + limit + "."}
}

// followShortcuts takes remainder under sc through every shortcut its target
// runs into. The caller's role is checked on each OneLake target workspace on
// the way, as it is for a single shortcut.
func (s *Service) followShortcuts(sc *store.Shortcut, remainder, principalID string, hops shortcutHops) (shortcutEnd, *dfsError) {
	for {
		if sc.IsExternalTarget() {
			return shortcutEnd{external: sc, remainder: remainder, hops: hops}, nil
		}
		if derr := s.authorizeShortcut(sc, principalID); derr != nil {
			return shortcutEnd{}, derr
		}
		end := shortcutEnd{itemID: sc.TargetItem, path: joinPath(sc.TargetPath, remainder), hops: hops}
		// What the target stores wins over a shortcut of the same name, as it
		// does when the target item is read directly.
		_, err := s.Store.GetOneLakePath(end.itemID, end.path)
		if err == nil {
			return end, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return shortcutEnd{}, &dfsError{"InternalError", http.StatusInternalServerError, err.Error()}
		}
		next, rest, err := s.Store.ShortcutFor(end.itemID, end.path)
		if err != nil {
			return shortcutEnd{}, &dfsError{"InternalError", http.StatusInternalServerError, err.Error()}
		}
		if next == nil {
			return end, nil
		}
		var derr *dfsError
		if hops, derr = hops.then(sc, next); derr != nil {
			return shortcutEnd{}, derr
		}
		sc, remainder = next, rest
	}
}
