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
func updateNativeIndex(ctx context.Context, store storage.Store, list manifests.List, id, name string, root v1.Descriptor, data []byte, requireTagOwner bool) (rollbackFailed bool, retErr error) {
	previousOwner, err := indexAliasOwner(store, name)
	if err != nil {
		return false, err
	}
	if requireTagOwner && previousOwner != id {
		return false, fmt.Errorf("native index alias %q moved from %s to %q", name, id, previousOwner)
	}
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
	if err := verifyIndexAliasOwner(store, name, previousOwner); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	// Storage cannot remove individual big-data entries. If a later tag
	// operation fails, rollback restores the live records and the complete
	// digest snapshot can remain addressable.
	if err := retainIndexDigest(store, id, root.Digest, data); err != nil {
		return false, err
	}
	if name == "" || previousOwner == id {
		return false, nil
	}

	// Move an explicit alias only after the exact index and its children are
	// ready. A failed name write can have changed the native name map already.
	if err := verifyIndexAliasOwner(store, name, previousOwner); err != nil {
		return false, err
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	if err := store.AddNames(id, []string{name}); err != nil {
		return false, errors.Join(fmt.Errorf("tag native index %q: %w", name, err), restoreIndexAlias(store, name, id, previousOwner))
	}
	return false, nil
}

func indexAliasOwner(store storage.Store, name string) (string, error) {
	if name == "" {
		return "", nil
	}
	image, err := store.Image(name)
	if errors.Is(err, storage.ErrImageUnknown) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("look up native index alias %q: %w", name, err)
	}
	return image.ID, nil
}

func verifyIndexAliasOwner(store storage.Store, name, expected string) error {
	owner, err := indexAliasOwner(store, name)
	if err != nil {
		return err
	}
	if owner != expected {
		return fmt.Errorf("native index alias %q moved from %q to %q", name, expected, owner)
	}
	return nil
}

func restoreIndexAlias(store storage.Store, name, id, previousOwner string) error {
	owner, err := indexAliasOwner(store, name)
	if err == nil {
		switch owner {
		case previousOwner:
			return nil
		case id:
			if previousOwner == "" {
				err = store.RemoveNames(id, []string{name})
			} else {
				err = store.AddNames(previousOwner, []string{name})
			}
		default:
			err = fmt.Errorf("alias now belongs to %q", owner)
		}
	}
	if err != nil {
		return fmt.Errorf("restore native index alias %q: %w", name, err)
	}
	return nil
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
