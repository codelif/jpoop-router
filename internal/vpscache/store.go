package vpscache

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

const indexVersion = 1

type storedHeaders struct {
	ContentEncoding string `json:"content_encoding,omitempty"`
	ContentType     string `json:"content_type,omitempty"`
	RawLength       string `json:"raw_length"`
}

type entry struct {
	File    string        `json:"file"`
	SHA256  string        `json:"sha256"`
	Size    int64         `json:"size"`
	Access  uint64        `json:"access"`
	Headers storedHeaders `json:"headers"`
	active  int
}

type diskIndex struct {
	Version int               `json:"version"`
	Clock   uint64            `json:"clock"`
	Entries map[string]*entry `json:"entries"`
}

type store struct {
	mu       sync.Mutex
	dir      string
	objects  string
	index    string
	capacity int64
	used     int64
	reserved int64
	state    diskIndex
}

func openStore(dir string, capacity int64) (*store, error) {
	s := &store{
		dir:      dir,
		objects:  filepath.Join(dir, "objects"),
		index:    filepath.Join(dir, "index.json"),
		capacity: capacity,
		state: diskIndex{
			Version: indexVersion,
			Entries: make(map[string]*entry),
		},
	}
	if err := os.MkdirAll(s.objects, 0o700); err != nil {
		return nil, fmt.Errorf("create cache directory: %w", err)
	}
	if err := s.reconcile(); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *store) reconcile() error {
	rootFiles, err := os.ReadDir(s.dir)
	if err != nil {
		return fmt.Errorf("scan cache directory: %w", err)
	}
	for _, file := range rootFiles {
		if strings.HasPrefix(file.Name(), ".index-") {
			if err := os.Remove(filepath.Join(s.dir, file.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove incomplete cache index: %w", err)
			}
		}
	}

	data, err := os.ReadFile(s.index)
	indexMissing := errors.Is(err, os.ErrNotExist)
	switch {
	case err == nil:
		if err := json.Unmarshal(data, &s.state); err != nil {
			return fmt.Errorf("decode cache index: %w", err)
		}
		if s.state.Version != indexVersion || s.state.Entries == nil {
			return fmt.Errorf("unsupported cache index version %d", s.state.Version)
		}
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return fmt.Errorf("read cache index: %w", err)
	}

	files, err := os.ReadDir(s.objects)
	if err != nil {
		return fmt.Errorf("scan cache objects: %w", err)
	}
	known := make(map[string]bool, len(s.state.Entries))
	changed := false
	for key, item := range s.state.Entries {
		if item == nil || !validObjectName(item.File) {
			delete(s.state.Entries, key)
			changed = true
			continue
		}
		path := filepath.Join(s.objects, item.File)
		info, statErr := os.Stat(path)
		if statErr != nil || !info.Mode().IsRegular() || info.Size() != item.Size || !fileDigestMatches(path, item.SHA256) {
			_ = os.Remove(path)
			delete(s.state.Entries, key)
			changed = true
			continue
		}
		known[item.File] = true
		s.used += info.Size()
	}
	for _, file := range files {
		if !known[file.Name()] {
			if err := os.Remove(filepath.Join(s.objects, file.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("remove incomplete cache object: %w", err)
			}
			changed = true
		}
	}
	if s.used > s.capacity {
		if err := s.evictLocked(0); err != nil {
			return err
		}
		changed = true
	}
	if changed || indexMissing {
		return s.writeIndexLocked()
	}
	return nil
}

func validObjectName(name string) bool {
	if len(name) != 70 || filepath.Ext(name) != ".chunk" {
		return false
	}
	_, err := hex.DecodeString(name[:64])
	return err == nil
}

func fileDigestMatches(path, want string) bool {
	file, err := os.Open(path)
	if err != nil {
		return false
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return false
	}
	return hex.EncodeToString(hash.Sum(nil)) == want
}

type storedObject struct {
	file    *os.File
	size    int64
	headers storedHeaders
	close   func()
}

func (o *storedObject) Close() error {
	err := o.file.Close()
	o.close()
	return err
}

func (s *store) get(key string) (*storedObject, bool) {
	s.mu.Lock()
	item, ok := s.state.Entries[key]
	if !ok {
		s.mu.Unlock()
		return nil, false
	}
	copy := *item
	item.active++
	s.mu.Unlock()
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() {
			s.mu.Lock()
			if current := s.state.Entries[key]; current != nil && current.File == copy.File {
				current.active--
			}
			s.mu.Unlock()
		})
	}

	path := filepath.Join(s.objects, copy.File)
	file, err := os.Open(path)
	if err != nil || !openFileDigestMatches(file, copy.Size, copy.SHA256) {
		if file != nil {
			_ = file.Close()
		}
		release()
		s.removeIfCurrent(key, copy.File)
		return nil, false
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		_ = file.Close()
		release()
		return nil, false
	}

	s.mu.Lock()
	if current := s.state.Entries[key]; current != nil && current.File == copy.File {
		s.state.Clock++
		current.Access = s.state.Clock
	}
	s.mu.Unlock()
	return &storedObject{file: file, size: copy.Size, headers: copy.Headers, close: release}, true
}

func openFileDigestMatches(file *os.File, size int64, want string) bool {
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() != size {
		return false
	}
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return false
	}
	return hex.EncodeToString(hash.Sum(nil)) == want
}

func (s *store) removeIfCurrent(key, file string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item := s.state.Entries[key]
	if item == nil || item.File != file || item.active != 0 {
		return
	}
	delete(s.state.Entries, key)
	s.used -= item.Size
	_ = os.Remove(filepath.Join(s.objects, item.File))
	_ = s.writeIndexLocked()
}

type reservation struct {
	store    *store
	bytes    int64
	released bool
}

// reserve accounts for the largest payload a fill can create before its temp
// file exists. Capacity covers object and incomplete payload bytes only; the
// small index and filesystem metadata deliberately remain outside this cap.
func (s *store) reserve(maximum int64) (*reservation, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if maximum < 0 || maximum > s.capacity {
		return nil, errors.New("object exceeds cache capacity")
	}
	usedBefore := s.used
	if err := s.evictLocked(maximum); err != nil {
		return nil, err
	}
	if s.used != usedBefore {
		if err := s.writeIndexLocked(); err != nil {
			return nil, err
		}
	}
	s.reserved += maximum
	return &reservation{store: s, bytes: maximum}, nil
}

func (r *reservation) release() {
	if r == nil || r.released {
		return
	}
	r.store.mu.Lock()
	if !r.released {
		r.store.reserved -= r.bytes
		r.released = true
	}
	r.store.mu.Unlock()
}

func (s *store) newTemp(r *reservation) (*os.File, error) {
	if r == nil || r.store != s || r.released {
		return nil, errors.New("cache payload is not reserved")
	}
	return os.CreateTemp(s.objects, ".incomplete-*")
}

func (s *store) put(key string, temp *os.File, size int64, digest string, headers storedHeaders, r *reservation) (*entry, error) {
	nameHash := sha256.Sum256([]byte(key))
	name := hex.EncodeToString(nameHash[:]) + ".chunk"
	destination := filepath.Join(s.objects, name)

	s.mu.Lock()
	defer s.mu.Unlock()
	if r == nil || r.store != s || r.released || size < 0 || size > r.bytes {
		return nil, errors.New("cache payload exceeds reservation")
	}
	if size > s.capacity {
		return nil, errors.New("object exceeds cache capacity")
	}
	if old := s.state.Entries[key]; old != nil {
		if old.active != 0 {
			return nil, errors.New("cache object is currently active")
		}
		s.used -= old.Size
		delete(s.state.Entries, key)
	}
	if err := os.Rename(temp.Name(), destination); err != nil {
		return nil, fmt.Errorf("commit cache object: %w", err)
	}
	if err := syncDirectory(s.objects); err != nil {
		_ = os.Remove(destination)
		return nil, err
	}
	s.state.Clock++
	item := &entry{File: name, SHA256: digest, Size: size, Access: s.state.Clock, Headers: headers}
	s.state.Entries[key] = item
	s.used += size
	s.reserved -= r.bytes
	r.released = true
	if err := s.writeIndexLocked(); err != nil {
		delete(s.state.Entries, key)
		s.used -= size
		_ = os.Remove(destination)
		return nil, err
	}
	copy := *item
	return &copy, nil
}

func (s *store) evictLocked(incoming int64) error {
	type candidate struct {
		key    string
		access uint64
	}
	items := make([]candidate, 0, len(s.state.Entries))
	available := s.capacity - s.used - s.reserved
	for key, item := range s.state.Entries {
		if item.active == 0 {
			items = append(items, candidate{key: key, access: item.Access})
			available += item.Size
		}
	}
	if incoming > available {
		return errors.New("cache capacity is busy")
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].access == items[j].access {
			return items[i].key < items[j].key
		}
		return items[i].access < items[j].access
	})
	for _, candidate := range items {
		if incoming <= s.capacity-s.used-s.reserved {
			break
		}
		item := s.state.Entries[candidate.key]
		if err := os.Remove(filepath.Join(s.objects, item.File)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("evict cache object: %w", err)
		}
		delete(s.state.Entries, candidate.key)
		s.used -= item.Size
	}
	if incoming > s.capacity-s.used-s.reserved {
		return errors.New("cache capacity is busy")
	}
	return nil
}

func (s *store) writeIndexLocked() error {
	data, err := json.MarshalIndent(s.state, "", "  ")
	if err != nil {
		return err
	}
	temp, err := os.CreateTemp(s.dir, ".index-*")
	if err != nil {
		return fmt.Errorf("create cache index: %w", err)
	}
	name := temp.Name()
	defer os.Remove(name)
	if err := temp.Chmod(0o600); err != nil {
		temp.Close()
		return err
	}
	if _, err := temp.Write(data); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, s.index); err != nil {
		return fmt.Errorf("commit cache index: %w", err)
	}
	return syncDirectory(s.dir)
}

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
