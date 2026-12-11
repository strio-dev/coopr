package imagestore_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/opencontainers/go-digest"
	"github.com/opencontainers/image-spec/specs-go"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/strio-dev/coopr/internal/imagestore"
	"github.com/strio-dev/coopr/internal/oci"
	"go.podman.io/common/libimage/manifests"
	"go.podman.io/storage"
)

func TestUpdateStoredIndexRestoresLiveAliases(t *testing.T) {
	const (
		manifestKey  = storage.ImageDigestBigDataKey
		instancesKey = "instances.json"
		artifactsKey = "artifacts.json"
	)
	writeFailure := errors.New("injected index write failure")
	for _, tc := range []struct {
		name     string
		writeKey string
		cancel   bool
	}{
		{name: "instance record write", writeKey: instancesKey},
		{name: "artifact record write", writeKey: artifactsKey},
		{name: "manifest record write", writeKey: manifestKey},
		{name: "cancel before commit", writeKey: manifestKey, cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			store := testVFSStore(t)
			backend := store.Backend
			platform := v1.Platform{OS: "linux", Architecture: "amd64"}
			makeIndex := func(label string) (v1.Descriptor, []byte, v1.Descriptor, string) {
				t.Helper()
				layout, child, id := testLayoutPlatform(t, label, platform)
				if _, err := store.SeedLayout(ctx, layout, child, ""); err != nil {
					t.Fatal(err)
				}
				child.Platform = &platform
				data, err := json.Marshal(v1.Index{
					Versioned: specs.Versioned{SchemaVersion: 2}, MediaType: v1.MediaTypeImageIndex,
					Manifests: []v1.Descriptor{child},
				})
				if err != nil {
					t.Fatal(err)
				}
				return oci.Descriptor(v1.MediaTypeImageIndex, data), data, child, id.Encoded()
			}
			before, beforeData, beforeChild, beforeChildID := makeIndex("prior")
			next, nextData, nextChild, nextChildID := makeIndex("candidate")
			id, err := store.WriteStoredIndex(ctx, before, beforeData, map[digest.Digest]string{beforeChild.Digest: beforeChildID}, "live")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.Tag(id, "alias"); err != nil {
				t.Fatal(err)
			}
			// Preserve the original bytes of the valid native artifact record,
			// even though libimage serializes them in compact form.
			if err := backend.SetImageBigData(id, artifactsKey, []byte("{ }\n"), nil); err != nil {
				t.Fatal(err)
			}
			readRecords := func() map[string][]byte {
				t.Helper()
				keys, err := backend.ListImageBigData(id)
				if err != nil {
					t.Fatal(err)
				}
				records := make(map[string][]byte, len(keys))
				for _, key := range keys {
					records[key], err = backend.ImageBigData(id, key)
					if err != nil {
						t.Fatal(err)
					}
				}
				return records
			}
			original := readRecords()
			fault := &faultingIndexStore{Store: backend, id: id, key: tc.writeKey, afterWrite: func() error {
				if tc.cancel {
					cancel()
					return nil
				}
				return writeFailure
			}}
			lock, err := manifests.LockerForImage(backend, id)
			if err != nil {
				t.Fatal(err)
			}
			lock.Lock()
			gotID, err := imagestore.FromStore(fault).UpdateStoredIndex(ctx, id, next, nextData, map[digest.Digest]string{nextChild.Digest: nextChildID}, "live")
			lock.Unlock()
			expected := writeFailure
			if tc.cancel {
				expected = context.Canceled
			}
			if !fault.triggered || gotID != "" || !errors.Is(err, expected) {
				t.Fatalf("update ID=%q err=%v fault triggered=%v", gotID, err, fault.triggered)
			}
			if actual := readRecords(); len(actual) != len(original) {
				t.Fatalf("update changed native record count to %d from %d", len(actual), len(original))
			} else {
				for key, want := range original {
					if !bytes.Equal(actual[key], want) {
						t.Errorf("native record %q changed after rollback", key)
					}
				}
			}
			for _, alias := range []string{"localhost/live:latest", "localhost/alias:latest", id} {
				image, err := backend.Image(alias)
				if err != nil || image.ID != id || !slices.Contains(image.Digests, before.Digest) || slices.Contains(image.Digests, next.Digest) {
					t.Fatalf("native lookup %q = %+v, %v", alias, image, err)
				}
				selection, err := oci.ResolveStoredImage(t.Context(), backend, alias, platform)
				if err != nil || selection.Root.Digest != before.Digest || selection.Selected.Digest != beforeChild.Digest {
					t.Fatalf("native selection %q = %+v, %v", alias, selection, err)
				}
			}
			_, list, err := manifests.LoadFromImage(backend, id)
			if err != nil || !slices.Equal(list.Instances(), []digest.Digest{beforeChild.Digest}) {
				t.Fatalf("load native list after rollback: %v", err)
			}
			if _, err := backend.Image("localhost/live@" + nextChild.Digest.String()); !errors.Is(err, storage.ErrImageUnknown) {
				t.Fatalf("failed update left a candidate child name: %v", err)
			}
		})
	}
}

type faultingIndexStore struct {
	storage.Store
	id, key    string
	afterWrite func() error
	triggered  bool
}

func (s *faultingIndexStore) SetImageBigData(id, key string, data []byte, digester func([]byte) (digest.Digest, error)) error {
	err := s.Store.SetImageBigData(id, key, data, digester)
	if err == nil && id == s.id && key == s.key && !s.triggered {
		s.triggered = true
		return s.afterWrite()
	}
	return err
}
