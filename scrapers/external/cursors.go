package external

import "sync"

// cursorKey is one external scraper of a ScrapeConfig.
type cursorKey struct {
	scraper string
	index   int
	plugin  string
}

// cursorStore remembers, for the life of this process, where each scraper got to.
// A scrape only starts from what an earlier one saved: results that were lost
// are read again.
type cursorStore struct {
	mu      sync.Mutex
	pending map[cursorKey]string
	kept    map[cursorKey]string
}

var cursors = &cursorStore{pending: map[cursorKey]string{}, kept: map[cursorKey]string{}}

// start is where a scrape goes on from. What an earlier one reached without its
// results being saved is forgotten.
func (s *cursorStore) start(key cursorKey) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.pending, key)
	return s.kept[key]
}

// reached does nothing for a ScrapeConfig that is not stored: it has no ID to
// tell it from another.
func (s *cursorStore) reached(key cursorKey, cursor string) {
	if key.scraper == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pending[key] = cursor
}

// Saved says that the results of the last scrape of a ScrapeConfig are stored.
func Saved(scraperID string) {
	cursors.mu.Lock()
	defer cursors.mu.Unlock()
	for key, cursor := range cursors.pending {
		if key.scraper == scraperID {
			cursors.kept[key] = cursor
			delete(cursors.pending, key)
		}
	}
}
