package cache

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"testing"

	digest "github.com/opencontainers/go-digest"
	v1 "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/strio-dev/coopr/internal/oci"
	"oras.land/oras-go/v2"
	orasoci "oras.land/oras-go/v2/content/oci"
)

type publicationByteCounter struct {
	oras.Target
	layerBytes int64
}

type publicationCountReader struct {
	io.ReadCloser
	total *int64
}

func (r publicationCountReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	*r.total += int64(n)
	return n, err
}
func (c *publicationByteCounter) Fetch(ctx context.Context, desc v1.Descriptor) (io.ReadCloser, error) {
	stream, err := c.Target.Fetch(ctx, desc)
	if err != nil {
		return nil, err
	}
	if desc.MediaType == v1.MediaTypeImageLayer {
		return publicationCountReader{stream, &c.layerBytes}, nil
	}
	return stream, nil
}

func TestGraphPublicationVerificationReadsLinearLayerBytes(t *testing.T) {
	for _, depth := range []int{1, 4, 8} {
		t.Run(string(rune('0'+depth)), func(t *testing.T) {
			source, err := orasoci.New(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			counter := &publicationByteCounter{Target: source}
			independent := &publicationByteCounter{Target: source}
			verified := map[digest.Digest]v1.Descriptor{}
			var images, layers []v1.Descriptor
			var diffs []digest.Digest
			const layerSize = 4096
			for step := range depth {
				data := bytes.Repeat([]byte{byte(step + 1)}, layerSize)
				layer := oci.Descriptor(v1.MediaTypeImageLayer, data)
				if err := source.Push(t.Context(), layer, bytes.NewReader(data)); err != nil {
					t.Fatal(err)
				}
				layers = append(layers, layer)
				diffs = append(diffs, layer.Digest)
				config := pushGraphTestJSON(t, source, v1.MediaTypeImageConfig, v1.Image{RootFS: v1.RootFS{Type: "layers", DiffIDs: diffs}})
				image := pushGraphTestJSON(t, source, v1.MediaTypeImageManifest, oci.VersionedManifest(config, layers, ""))
				images = append(images, image)
				if err := verifyPublicationGraphImages(t.Context(), counter, images, verified); err != nil {
					t.Fatal(err)
				}
				if err := verifyPublicationGraphImages(t.Context(), independent, images, nil); err != nil {
					t.Fatal(err)
				}
			}
			want := int64(depth * layerSize)
			if counter.layerBytes != want {
				t.Fatalf("prefix depth %d read %d layer bytes, want %d", depth, counter.layerBytes, want)
			}
			independentWant := int64(depth * (depth + 1) / 2 * layerSize)
			if independent.layerBytes != independentWant {
				t.Fatalf("independent prefix validation read %d bytes, want %d", independent.layerBytes, independentWant)
			}
			t.Logf("depth=%d reused_layer_bytes=%d independent_prefix_bytes=%d", depth, counter.layerBytes, independent.layerBytes)
			// A separate operation has no right to trust the previous staging session.
			counter.layerBytes = 0
			if err := verifyPublicationGraphImages(t.Context(), counter, images, nil); err != nil {
				t.Fatal(err)
			}
			if counter.layerBytes != want {
				t.Fatalf("independent validation read %d layer bytes, want %d", counter.layerBytes, want)
			}
		})
	}
}

func TestGraphPublisherRoundTripAndDescriptorConflict(t *testing.T) {
	record, path := graphFixture(t)
	source, err := orasoci.New(path)
	if err != nil {
		t.Fatal(err)
	}
	publisher := NewGraphPublisher(source)
	store, err := NewLocalStore(t.Context(), t.TempDir(), t.TempDir(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := publisher.PutGraph(t.Context(), store, record.Root, record); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := store.LookupGraph(t.Context(), record.Root); err != nil {
		t.Fatal(err)
	}
	// Ordinary metadata disagreement must be rejected even for reused identities.
	data, err := fetchVerified(t.Context(), source, record.Results[0].Image, maxImageRecordBytes)
	if err != nil {
		t.Fatal(err)
	}
	var manifest v1.Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	manifest.Layers[0].Size++
	changed := pushGraphTestJSON(t, source, v1.MediaTypeImageManifest, manifest)
	if err := verifyPublicationGraphImages(t.Context(), source, []v1.Descriptor{changed}, publisher.verified); err == nil {
		t.Fatal("accepted inconsistent reused descriptor")
	}
}
