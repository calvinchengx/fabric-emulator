package onelake

import (
	"errors"
	"net/http"

	"github.com/calvinchengx/fabric-emulator/internal/store"
)

// errShortcutRefused ends a walk at a target the caller may not read; the
// refusal itself is carried beside it.
var errShortcutRefused = errors.New("shortcut target refused")

// followShortcuts takes remainder under sc through every shortcut its target
// runs into (store.FollowShortcuts). The caller's role is checked on each
// OneLake target workspace on the way, as it is for a single shortcut.
func (s *Service) followShortcuts(sc *store.Shortcut, remainder, principalID string, hops store.ShortcutHops) (store.ShortcutEnd, *dfsError) {
	var refused *dfsError
	end, err := s.Store.FollowShortcuts(sc, remainder, hops, func(sc *store.Shortcut) error {
		if refused = s.authorizeShortcut(sc, principalID); refused != nil {
			return errShortcutRefused
		}
		return nil
	})
	var deep *store.ShortcutDepthError
	switch {
	case err == nil:
		return end, nil
	case refused != nil:
		return store.ShortcutEnd{}, refused
	case errors.As(err, &deep):
		return store.ShortcutEnd{}, &dfsError{"ShortcutChainTooDeep", http.StatusBadRequest, deep.Error()}
	}
	return store.ShortcutEnd{}, &dfsError{"InternalError", http.StatusInternalServerError, err.Error()}
}
