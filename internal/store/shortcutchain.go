package store

import (
	"errors"
	"fmt"
	"strings"
)

// OneLake's two documented limits on shortcuts that lead to shortcuts
// (onelake/onelake-shortcuts.md, "Limitations"): "The maximum number of direct
// shortcuts to shortcut links is 5" and "A single OneLake path supports up to
// 10 shortcuts". They also end a cycle.
const (
	MaxDirectShortcutLinks = 5
	MaxShortcutsInPath     = 10
)

// ShortcutHops is how far a resolution has come: the shortcuts traversed, and
// how many of those links were direct, from a shortcut whose target is itself
// a shortcut or lies inside one.
type ShortcutHops struct{ Shortcuts, Direct int }

// OneShortcut is a resolution that has just entered its first shortcut.
var OneShortcut = ShortcutHops{Shortcuts: 1}

// ShortcutDepthError is a chain past one of the two limits.
type ShortcutDepthError struct{ Limit string }

func (e *ShortcutDepthError) Error() string {
	return "The path goes through more than " + e.Limit + "."
}

// ShortcutSource is one OneLake location a chain reads from on its way: a
// shortcut's target workspace and item, and the path taken there.
type ShortcutSource struct{ WorkspaceID, ItemID, Path string }

// ShortcutEnd is where a chain of shortcuts comes out: a remainder under an
// external shortcut's target, or a path of a OneLake item. Sources are the
// OneLake locations passed through to get there, the end included, in order.
type ShortcutEnd struct {
	Sources   []ShortcutSource
	External  *Shortcut
	Remainder string
	ItemID    string
	Path      string
	Hops      ShortcutHops
}

// then counts the step from sc into next, which sc's target runs through.
func (h ShortcutHops) then(sc, next *Shortcut) (ShortcutHops, error) {
	h.Shortcuts++
	at := joinSegments(next.Path, next.Name)
	if sc.TargetPath == at || strings.HasPrefix(sc.TargetPath, at+"/") {
		h.Direct++
	}
	switch {
	case h.Direct > MaxDirectShortcutLinks:
		return h, &ShortcutDepthError{fmt.Sprintf("%d direct shortcut-to-shortcut links", MaxDirectShortcutLinks)}
	case h.Shortcuts > MaxShortcutsInPath:
		return h, &ShortcutDepthError{fmt.Sprintf("%d shortcuts in one path", MaxShortcutsInPath)}
	}
	return h, nil
}

// FollowShortcuts takes remainder under sc through every shortcut its target
// runs into. enter, when given, is asked before each OneLake target is entered,
// and its error ends the walk. What a target stores wins over a shortcut of the
// same name, as it does when the target item is read directly.
func (s *Store) FollowShortcuts(sc *Shortcut, remainder string, hops ShortcutHops, enter func(*Shortcut) error) (ShortcutEnd, error) {
	var sources []ShortcutSource
	for {
		if sc.IsExternalTarget() {
			return ShortcutEnd{Sources: sources, External: sc, Remainder: remainder, Hops: hops}, nil
		}
		if enter != nil {
			if err := enter(sc); err != nil {
				return ShortcutEnd{}, err
			}
		}
		end := ShortcutEnd{ItemID: sc.TargetItem, Path: joinSegments(sc.TargetPath, remainder), Hops: hops}
		sources = append(sources, ShortcutSource{WorkspaceID: sc.TargetWorkspace, ItemID: end.ItemID, Path: end.Path})
		end.Sources = sources
		_, err := s.GetOneLakePath(end.ItemID, end.Path)
		if err == nil {
			return end, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return ShortcutEnd{}, err
		}
		next, rest, err := s.ShortcutFor(end.ItemID, end.Path)
		if err != nil {
			return ShortcutEnd{}, err
		}
		if next == nil {
			return end, nil
		}
		if hops, err = hops.then(sc, next); err != nil {
			return ShortcutEnd{}, err
		}
		sc, remainder = next, rest
	}
}

// joinSegments joins the non-empty segments of a path with slashes.
func joinSegments(segments ...string) string {
	var out []string
	for _, s := range segments {
		if s != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, "/")
}

// Under is an external shortcut narrowed to remainder below its target, so a
// reader that takes a shortcut's root as the table's reads the right folder.
func (sc *Shortcut) Under(remainder string) *Shortcut {
	if remainder == "" {
		return sc
	}
	out := *sc
	out.TargetPath = joinSegments(sc.TargetPath, sc.TargetTable, remainder)
	out.TargetTable = ""
	return &out
}
