package chatterbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
)

// FloorStore keeps the seller's secret lowest prices, keyed by exact listing
// title. Buyers only ever see a floor when the bot counters at it.
type FloorStore struct {
	Path   string
	mu     sync.Mutex
	floors map[string]int
}

type floorFile struct {
	Floors map[string]int `json:"floors"`
}

// LoadFloors reads the floor file; a missing file means no floors yet.
func LoadFloors(path string) (*FloorStore, error) {
	f := &FloorStore{Path: path, floors: map[string]int{}}
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return f, nil
	}
	if err != nil {
		return nil, err
	}
	var ff floorFile
	if err := json.Unmarshal(raw, &ff); err != nil {
		return nil, fmt.Errorf("floor file: %w", err)
	}
	for title, floor := range ff.Floors {
		if floor > 0 {
			f.floors[title] = floor
		}
	}
	return f, nil
}

// Get returns the floor for an exact listing title.
func (f *FloorStore) Get(title string) (int, bool) {
	if f == nil {
		return 0, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.floors[title]
	return v, ok
}

// All returns a copy of every floor.
func (f *FloorStore) All() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string]int, len(f.floors))
	for k, v := range f.floors {
		out[k] = v
	}
	return out
}

// Set stores a floor and writes the file; on a write error nothing changes.
func (f *FloorStore) Set(title string, floor int) error {
	if floor <= 0 {
		return errors.New("floor must be above zero")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	old, had := f.floors[title]
	f.floors[title] = floor
	if err := f.saveLocked(); err != nil {
		if had {
			f.floors[title] = old
		} else {
			delete(f.floors, title)
		}
		return err
	}
	return nil
}

// Delete removes a floor; false means there was none.
func (f *FloorStore) Delete(title string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	old, had := f.floors[title]
	if !had {
		return false, nil
	}
	delete(f.floors, title)
	if err := f.saveLocked(); err != nil {
		f.floors[title] = old
		return false, err
	}
	return true, nil
}

func (f *FloorStore) saveLocked() error {
	return WriteAtomic(f.Path, floorFile{Floors: f.floors})
}
