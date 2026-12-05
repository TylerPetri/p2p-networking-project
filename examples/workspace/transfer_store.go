package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	chunkBytes       = 64 * 1024
	fileLimit        = 8 * 1024 * 1024
	diskLimit        = 32 * 1024 * 1024
	recordLimit      = 8
	transferLifetime = 24 * time.Hour
)

type manifest struct {
	Version int
	ID      string
	Size    int64
	Chunks  []string
	Digest  string
	Expires int64
}

type receiverRecord struct {
	Manifest                                                             manifest
	ManifestDigest, Token                                                string
	Sender, SenderSigner, Receiver, ReceiverSigner, Network, Application string
	Next                                                                 int
	Publishing, Complete                                                 bool
}

type senderRecord struct {
	Manifest                                                                   manifest
	Path, Receiver, ReceiverSigner, Sender, SenderSigner, Network, Application string
}

type transferStore struct {
	root string
	lock *os.File
	mu   sync.Mutex
	busy map[string]bool
}

func openTransferStore(root string) (*transferStore, error) {
	if err := os.MkdirAll(root, 0700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(root)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("transfer directory must be a private, real directory")
	}
	lock, err := os.Open(root)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		_ = lock.Close()
		return nil, fmt.Errorf("transfer directory in use: %w", err)
	}
	return &transferStore{root: root, lock: lock, busy: make(map[string]bool)}, nil
}

func hexSize(value string, bytes int) bool {
	if len(value) != bytes*2 {
		return false
	}
	data, err := hex.DecodeString(value)
	return err == nil && hex.EncodeToString(data) == value
}

func digest(data []byte) string { sum := sha256.Sum256(data); return hex.EncodeToString(sum[:]) }

func (m manifest) validate(now time.Time) error {
	if m.Version != 1 || !hexSize(m.ID, 16) || !hexSize(m.Digest, 32) || m.Size < 0 || m.Size > fileLimit ||
		m.Expires <= now.Unix() || m.Expires > now.Add(transferLifetime).Unix() ||
		len(m.Chunks) != int((m.Size+chunkBytes-1)/chunkBytes) {
		return errors.New("invalid or expired manifest")
	}
	for _, hash := range m.Chunks {
		if !hexSize(hash, 32) {
			return errors.New("invalid chunk digest")
		}
	}
	return nil
}

func (m manifest) key() string {
	data, _ := json.Marshal(m)
	return digest(data)
}

func (m manifest) length(index int) int {
	return int(min(int64(chunkBytes), m.Size-int64(index)*chunkBytes))
}

func (m manifest) prefix(next int) int64 { return min(int64(next)*chunkBytes, m.Size) }

func openSource(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && (!info.Mode().IsRegular() || info.Size() > fileLimit) {
		err = errors.New("source must be a regular file of at most 8 MiB")
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func inspectFile(path, id string, expiry int64) (manifest, error) {
	f, info, err := openSource(path)
	if err != nil {
		return manifest{}, err
	}
	defer f.Close()
	m := manifest{Version: 1, ID: id, Size: info.Size(), Chunks: []string{}, Expires: expiry}
	hash := sha256.New()
	block := make([]byte, chunkBytes)
	for offset := int64(0); offset < m.Size; offset += chunkBytes {
		n := int(min(chunkBytes, m.Size-offset))
		if _, err := io.ReadFull(f, block[:n]); err != nil {
			return manifest{}, err
		}
		_, _ = hash.Write(block[:n])
		m.Chunks = append(m.Chunks, digest(block[:n]))
	}
	m.Digest = hex.EncodeToString(hash.Sum(nil))
	return m, m.validate(time.Now())
}

func (s *transferStore) path(id, suffix string) string { return filepath.Join(s.root, id+suffix) }

func loadRecord[T any](path string) (T, error) {
	var out T
	f, err := os.Open(path)
	if err != nil {
		return out, err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 32*1024+1))
	if err != nil {
		return out, err
	}
	if len(raw) > 32*1024 {
		return out, errors.New("oversized local transfer record")
	}
	err = json.Unmarshal(raw, &out)
	return out, err
}

func (s *transferStore) save(path string, record any) error {
	data, err := json.Marshal(record)
	if err != nil {
		return err
	}
	temp := path + ".tmp"
	f, err := os.OpenFile(temp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err := os.Rename(temp, path); err != nil {
		return err
	}
	return s.lock.Sync()
}

func (s *transferStore) reserve(suffix string, bytes int64) error {
	labels, err := os.ReadDir(s.root)
	if err != nil {
		return err
	}
	count := 0
	for _, label := range labels {
		if filepath.Ext(label.Name()) != suffix {
			continue
		}
		count++
		if suffix == ".incoming" {
			record, err := loadRecord[receiverRecord](filepath.Join(s.root, label.Name()))
			if err != nil {
				return err
			}
			bytes += record.Manifest.Size
		}
	}
	if count >= recordLimit || bytes > diskLimit {
		return errors.New("transfer record or disk quota exhausted")
	}
	return nil
}

func (s *transferStore) reconcile(r *receiverRecord) error {
	if r.Complete {
		return nil
	}
	if r.Next < 0 || r.Next > len(r.Manifest.Chunks) {
		return errors.New("invalid local verified chunk index")
	}
	path := s.path(r.Manifest.ID, ".part")
	if r.Publishing {
		if _, err := os.Lstat(s.path(r.Manifest.ID, ".file")); err == nil {
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			defer f.Close()
			return s.publish(r, f)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	block := make([]byte, chunkBytes)
	valid := 0
	for valid < r.Next {
		data := block[:r.Manifest.length(valid)]
		if _, err := io.ReadFull(f, data); err != nil || digest(data) != r.Manifest.Chunks[valid] {
			break
		}
		valid++
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if size := r.Manifest.prefix(valid); info.Size() != size || r.Next != valid {
		if err := f.Truncate(size); err != nil {
			return err
		}
		if err := f.Sync(); err != nil {
			return err
		}
		r.Next = valid
		r.Publishing = false
		return s.save(s.path(r.Manifest.ID, ".incoming"), r)
	}
	return nil
}

func (s *transferStore) appendChunk(r *receiverRecord, f *os.File, index int, chunk []byte) error {
	if index != r.Next || index >= len(r.Manifest.Chunks) ||
		len(chunk) != r.Manifest.length(index) || digest(chunk) != r.Manifest.Chunks[index] {
		return errors.New("unexpected chunk index, size or digest")
	}
	if _, err := f.WriteAt(chunk, r.Manifest.prefix(index)); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	r.Next++
	return s.save(s.path(r.Manifest.ID, ".incoming"), r)
}

func (s *transferStore) publish(r *receiverRecord, f *os.File) error {
	if r.Next != len(r.Manifest.Chunks) {
		return errors.New("file incomplete")
	}
	hash := sha256.New()
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	n, err := io.Copy(hash, io.LimitReader(f, r.Manifest.Size+1))
	if err != nil || n != r.Manifest.Size || hex.EncodeToString(hash.Sum(nil)) != r.Manifest.Digest {
		return errors.New("whole-file verification failed")
	}
	if err := f.Sync(); err != nil {
		return err
	}
	recordPath := s.path(r.Manifest.ID, ".incoming")
	r.Publishing = true
	if err := s.save(recordPath, r); err != nil {
		return err
	}
	part, final := s.path(r.Manifest.ID, ".part"), s.path(r.Manifest.ID, ".file")
	if err := os.Link(part, final); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return err
		}
		source, sourceErr := f.Stat()
		target, targetErr := os.Lstat(final)
		if sourceErr != nil || targetErr != nil || !os.SameFile(source, target) {
			return errors.New("receiver destination already exists")
		}
	}
	if err := s.lock.Sync(); err != nil {
		return err
	}
	r.Complete = true
	if err := s.save(recordPath, r); err != nil {
		return err
	}
	if err := os.Remove(part); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return s.lock.Sync()
}
