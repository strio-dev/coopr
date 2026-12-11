package imagestore

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"go.podman.io/common/libimage/manifests"
	"go.podman.io/storage"
)

// stageIndexStore lets libimage serialize its private records without writing
// its normalized manifest or updating any live records.
type stageIndexStore struct {
	storage.Store
	records []storage.ImageBigDataOption
}

func (s *stageIndexStore) CreateImage(id string, _ []string, _, _ string, options *storage.ImageOptions) (*storage.Image, error) {
	s.records = options.BigData
	return &storage.Image{ID: id}, nil
}

// updateNativeIndex runs under the caller's native manifest-list lock. Storage
// has no multi-record transaction or big-data deletion API. Stage the records
// and restore every attempted live write on failure, including a write that
// returned an error after changing its data file.
func updateNativeIndex(ctx context.Context, store storage.Store, list manifests.List, id, name string, root v1.Descriptor, data []byte) (rollbackFailed bool, retErr error) {
	staged := &stageIndexStore{Store: store}
	if _, err := list.SaveToImage(staged, id, nil, root.MediaType); err != nil {
		return false, fmt.Errorf("prepare native image index: %w", err)
	}

	type update struct {
		record   storage.ImageBigDataOption
		previous []byte
		digest   digest.Digest
	}
	var metadata []update
	var manifest update
	for _, record := range staged.records {
		previous, err := store.ImageBigData(id, record.Key)
		// Older native lists omit artifacts.json. libimage treats its absence
		// as an empty object, and adding runnable instances leaves it empty.
		if record.Key == "artifacts.json" && errors.Is(err, os.ErrNotExist) && bytes.Equal(record.Data, []byte("{}")) {
			continue
		}
		if err != nil {
			return false, fmt.Errorf("snapshot native index record %q: %w", record.Key, err)
		}
		if record.Key == storage.ImageDigestBigDataKey {
			previousDigest, err := store.ImageBigDataDigest(id, record.Key)
			if err != nil {
				return false, fmt.Errorf("snapshot native index digest: %w", err)
			}
			record.Data, record.Digest = data, root.Digest
			manifest = update{record: record, previous: previous, digest: previousDigest}
		} else if !bytes.Equal(previous, record.Data) {
			metadata = append(metadata, update{record: record, previous: previous})
		}
	}
	if manifest.record.Key == "" {
		return false, errors.New("prepared native image index has no manifest record")
	}

	// Digest-specific files are immutable snapshots. Keep the previous
	// default addressable before replacing it, including for lists created
	// by a native client that only wrote a default manifest.
	if err := retainIndexDigest(store, id, manifest.digest, manifest.previous); err != nil {
		return false, err
	}
	// Publish the exact default manifest after its instance/artifact records.
	updates := append(metadata, manifest)
	attempted := 0
	defer func() {
		if retErr == nil {
			return
		}
		for i := attempted - 1; i >= 0; i-- {
			item := updates[i]
			if err := setIndexRecord(store, id, item.record.Key, item.previous, item.digest); err != nil {
				rollbackFailed = true
				retErr = errors.Join(retErr, fmt.Errorf("restore native index record %q: %w", item.record.Key, err))
			}
		}
	}()
	for i, item := range updates {
		if err := ctx.Err(); err != nil {
			return false, err
		}
		attempted = i + 1
		if err := setIndexRecord(store, id, item.record.Key, item.record.Data, item.record.Digest); err != nil {
			return false, fmt.Errorf("write native index record %q: %w", item.record.Key, err)
		}
	}
	stored, err := store.ImageBigData(id, storage.ImageDigestBigDataKey)
	if err != nil {
		return false, fmt.Errorf("verify exact native index %s: %w", root.Digest, err)
	}
	if !bytes.Equal(stored, data) {
		return false, fmt.Errorf("native index %s differs from source manifest", root.Digest)
	}
	// The invoking tag is already on this ID. Leave its aliases in place
	// and reject a concurrent retag before committing the updated digest.
	if name != "" {
		image, err := store.Image(name)
		if err != nil {
			return false, fmt.Errorf("verify native index alias %q: %w", name, err)
		}
		if image.ID != id {
			return false, fmt.Errorf("native index alias %q moved from %s to %s", name, id, image.ID)
		}
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// This is the commit point. A storage error here may leave a complete
	// immutable blob, but still rolls back the live manifest and its maps.
	return false, retainIndexDigest(store, id, root.Digest, data)
}

func retainIndexDigest(store storage.Store, id string, d digest.Digest, data []byte) error {
	key := storage.ImageDigestManifestBigDataNamePrefix + "-" + d.String()
	stored, err := store.ImageBigData(id, key)
	if err == nil {
		if !bytes.Equal(stored, data) {
			return fmt.Errorf("native index digest record %s differs from manifest", d)
		}
		storedDigest, err := store.ImageBigDataDigest(id, key)
		if err == nil && storedDigest == d {
			return nil
		}
		if err != nil && !errors.Is(err, storage.ErrDigestUnknown) {
			return fmt.Errorf("read native index digest metadata %s: %w", d, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read native index digest %s: %w", d, err)
	}
	if err := setIndexRecord(store, id, key, data, d); err != nil {
		return fmt.Errorf("retain native index digest %s: %w", d, err)
	}
	return nil
}

func setIndexRecord(store storage.Store, id, key string, data []byte, d digest.Digest) error {
	var digester func([]byte) (digest.Digest, error)
	if d != "" {
		digester = func([]byte) (digest.Digest, error) { return d, nil }
	}
	return store.SetImageBigData(id, key, data, digester)
}
