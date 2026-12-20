package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	stdlog "log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/partial"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/google/go-containerregistry/pkg/v1/validate"
	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v2"
)

// testRegistry is an in-process registry that counts manifest and blob GET requests
type testRegistry struct {
	host           string
	manifestGets   atomic.Int64
	blobGets       atomic.Int64
	failHead       atomic.Bool  // answer manifest HEAD requests with 405, like registries without HEAD support
	failHeadStatus atomic.Int64 // answer manifest HEAD requests with this status while failHeadWhile returns true
	failHeadWhile  atomic.Pointer[func() bool]
}

func newTestRegistry(t *testing.T) *testRegistry {
	t.Helper()
	r := &testRegistry{}
	h := registry.New(registry.Logger(stdlog.New(io.Discard, "", 0)))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case strings.Contains(req.URL.Path, "/manifests/"):
			if req.Method == http.MethodHead && r.failHead.Load() {
				w.WriteHeader(http.StatusMethodNotAllowed)
				return
			}
			if f := r.failHeadWhile.Load(); req.Method == http.MethodHead && f != nil && (*f)() {
				w.WriteHeader(int(r.failHeadStatus.Load()))
				return
			}
			if req.Method == http.MethodGet {
				r.manifestGets.Add(1)
			}
		case strings.Contains(req.URL.Path, "/blobs/"):
			if req.Method == http.MethodGet {
				r.blobGets.Add(1)
			}
		}
		h.ServeHTTP(w, req)
	}))
	t.Cleanup(srv.Close)
	r.host = strings.TrimPrefix(srv.URL, "http://")
	return r
}

func (r *testRegistry) ref(repoTag string) string { return r.host + "/" + repoTag }

// newCopyRefs returns a source and a target reference on separate registries.
// A single in-process registry shares its blob store across repositories, so
// a copy within one registry can't detect layers that failed to transfer.
func newCopyRefs(t *testing.T) (src, dst string) {
	t.Helper()
	srcReg, dstReg := newTestRegistry(t), newTestRegistry(t)
	return srcReg.ref("src/app:v1"), dstReg.ref("dst/app:v1")
}

func (r *testRegistry) resetCounters() {
	r.manifestGets.Store(0)
	r.blobGets.Store(0)
}

func testLogger() *log.Entry {
	l := log.New()
	l.SetOutput(io.Discard)
	l.SetLevel(log.DebugLevel)
	return log.NewEntry(l)
}

// captureLogger returns a logger writing warnings and above to the returned buffer
func captureLogger() (*log.Entry, *bytes.Buffer) {
	var buf bytes.Buffer
	l := log.New()
	l.SetOutput(&buf)
	l.SetLevel(log.WarnLevel)
	return log.NewEntry(l), &buf
}

func mustParseRef(t *testing.T, s string) name.Reference {
	t.Helper()
	ref, err := name.ParseReference(s)
	if err != nil {
		t.Fatal(err)
	}
	return ref
}

func mustPlatforms(t *testing.T, specs ...string) []v1.Platform {
	t.Helper()
	p, err := parsePlatforms(specs)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// randomImage returns a random image whose config file declares the given platform
func randomImage(t *testing.T, size int64, p v1.Platform) v1.Image {
	t.Helper()
	img, err := random.Image(size, 1)
	if err != nil {
		t.Fatal(err)
	}
	cf, err := img.ConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	cf = cf.DeepCopy()
	cf.OS, cf.Architecture, cf.Variant, cf.OSVersion = p.OS, p.Architecture, p.Variant, p.OSVersion
	img, err = mutate.ConfigFile(img, cf)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// buildIndex returns an index with one random image per platform. With attestations,
// every image gets a BuildKit style attestation manifest pointing to it.
func buildIndex(t *testing.T, mt types.MediaType, attestations bool, platforms ...string) v1.ImageIndex {
	t.Helper()
	var base v1.ImageIndex = empty.Index
	if mt != types.OCIImageIndex {
		base = mutate.IndexMediaType(empty.Index, mt)
	}

	var adds []mutate.IndexAddendum
	for _, spec := range platforms {
		p, err := v1.ParsePlatform(spec)
		if err != nil {
			t.Fatal(err)
		}
		img := randomImage(t, 64, *p)
		adds = append(adds, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{Platform: p}})

		if attestations {
			digest, err := img.Digest()
			if err != nil {
				t.Fatal(err)
			}
			unknown := v1.Platform{OS: "unknown", Architecture: "unknown"}
			att := randomImage(t, 32, unknown)
			adds = append(adds, mutate.IndexAddendum{Add: att, Descriptor: v1.Descriptor{
				Platform: &unknown,
				Annotations: map[string]string{
					dockerReferenceTypeAnnotation:   dockerAttestationManifest,
					dockerReferenceDigestAnnotation: digest.String(),
				},
			}})
		}
	}
	return mutate.AppendManifests(base, adds...)
}

func pushIndex(t *testing.T, ref string, idx v1.ImageIndex) v1.Hash {
	t.Helper()
	if err := remote.WriteIndex(mustParseRef(t, ref), idx); err != nil {
		t.Fatal(err)
	}
	d, err := idx.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func headDigest(t *testing.T, ref string) v1.Hash {
	t.Helper()
	desc, err := remote.Head(mustParseRef(t, ref))
	if err != nil {
		t.Fatal(err)
	}
	return desc.Digest
}

func runCopy(t *testing.T, src, dst string, platforms []v1.Platform) (copyResult, error) {
	t.Helper()
	return copyImage(context.Background(), testLogger(), src, dst, platforms, nil, nil)
}

// targetIndex fetches and fully validates the index at ref
func targetIndex(t *testing.T, ref string) (*remote.Descriptor, *v1.IndexManifest) {
	t.Helper()
	desc, err := remote.Get(mustParseRef(t, ref))
	if err != nil {
		t.Fatal(err)
	}
	idx, err := desc.ImageIndex()
	if err != nil {
		t.Fatal(err)
	}
	if err := validate.Index(idx); err != nil {
		t.Fatalf("target index is invalid: %s", err)
	}
	im, err := idx.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	return desc, im
}

func TestCopyImageIndexAllPlatforms(t *testing.T) {
	for _, mt := range []types.MediaType{types.OCIImageIndex, types.DockerManifestList} {
		t.Run(string(mt), func(t *testing.T) {
			src, dst := newCopyRefs(t)
			idx := buildIndex(t, mt, true, "linux/amd64", "linux/arm64/v8", "linux/arm/v7")
			srcDigest := pushIndex(t, src, idx)

			res, err := runCopy(t, src, dst, nil)
			if err != nil {
				t.Fatal(err)
			}
			if res.Skipped {
				t.Fatal("expected a copy, got skipped")
			}
			if res.Digest != srcDigest {
				t.Errorf("result digest %s, want %s", res.Digest, srcDigest)
			}
			if got := headDigest(t, dst); got != srcDigest {
				t.Errorf("target digest %s, want %s", got, srcDigest)
			}

			desc, im := targetIndex(t, dst)
			if desc.MediaType != mt || im.MediaType != mt {
				t.Errorf("target media type %q / %q, want %q", desc.MediaType, im.MediaType, mt)
			}
			if len(im.Manifests) != 6 {
				t.Errorf("target has %d manifests, want 6", len(im.Manifests))
			}
		})
	}
}

func TestCopyImageSingleImage(t *testing.T) {
	for _, platforms := range [][]v1.Platform{nil, mustPlatforms(t, "linux/arm64")} {
		src, dst := newCopyRefs(t)
		img, err := random.Image(128, 2)
		if err != nil {
			t.Fatal(err)
		}
		if err := remote.Write(mustParseRef(t, src), img); err != nil {
			t.Fatal(err)
		}
		want, _ := img.Digest()

		// a platform filter does not apply to single images
		res, err := runCopy(t, src, dst, platforms)
		if err != nil {
			t.Fatal(err)
		}
		if res.Skipped || res.Digest != want {
			t.Errorf("got %+v, want copy of %s", res, want)
		}
		if got := headDigest(t, dst); got != want {
			t.Errorf("target digest %s, want %s", got, want)
		}
		dstImg, err := remote.Image(mustParseRef(t, dst))
		if err != nil {
			t.Fatal(err)
		}
		if err := validate.Image(dstImg); err != nil {
			t.Errorf("target image is invalid: %s", err)
		}
	}
}

// rawManifest is a manifest with an arbitrary media type
type rawManifest struct {
	body []byte
	mt   types.MediaType
}

func (r rawManifest) RawManifest() ([]byte, error)        { return r.body, nil }
func (r rawManifest) MediaType() (types.MediaType, error) { return r.mt, nil }

func TestCopyImageErrors(t *testing.T) {
	reg := newTestRegistry(t)
	unsupported := reg.ref("src/unsupported:v1")
	if err := remote.Put(mustParseRef(t, unsupported), rawManifest{
		body: []byte(`{"schemaVersion":2}`),
		mt:   "application/vnd.example.unknown+json",
	}); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		src     string
		wantErr string
	}{
		{"missing source", reg.ref("src/missing:v1"), "failed to get source"},
		{"unsupported media type", unsupported, "unsupported media type"},
		{"invalid reference", "Invalid Reference!", "invalid source reference"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := runCopy(t, tt.src, reg.ref("dst/app:v1"), nil)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("got error %v, want it to contain %q", err, tt.wantErr)
			}
		})
	}
}

func TestCopyImagePlatformFilter(t *testing.T) {
	tests := []struct {
		name          string
		source        []string
		filter        []string
		wantPlatforms []string // platforms of the kept non-attestation manifests
	}{
		{
			name:          "spec without variant matches any variant",
			source:        []string{"linux/amd64", "linux/arm64/v8", "linux/arm/v7"},
			filter:        []string{"linux/arm64"},
			wantPlatforms: []string{"linux/arm64/v8"},
		},
		{
			name:          "multiple specs",
			source:        []string{"linux/amd64", "linux/arm64/v8", "linux/arm/v7", "linux/s390x"},
			filter:        []string{"linux/amd64", "linux/arm64"},
			wantPlatforms: []string{"linux/amd64", "linux/arm64/v8"},
		},
		{
			name:          "spec with variant matches exactly",
			source:        []string{"linux/arm/v6", "linux/arm/v7", "linux/arm64/v8"},
			filter:        []string{"linux/arm/v7"},
			wantPlatforms: []string{"linux/arm/v7"},
		},
		{
			name:          "arm64/v8 spec matches arm64 without variant",
			source:        []string{"linux/amd64", "linux/arm64"},
			filter:        []string{"linux/arm64/v8"},
			wantPlatforms: []string{"linux/arm64"},
		},
		{
			name:          "arm64 spec matches arm64/v8",
			source:        []string{"linux/amd64", "linux/arm64/v8"},
			filter:        []string{"linux/arm64"},
			wantPlatforms: []string{"linux/arm64/v8"},
		},
	}

	for _, mt := range []types.MediaType{types.OCIImageIndex, types.DockerManifestList} {
		for _, tt := range tests {
			t.Run(string(mt)+"/"+tt.name, func(t *testing.T) {
				src, dst := newCopyRefs(t)
				srcDigest := pushIndex(t, src, buildIndex(t, mt, true, tt.source...))

				res, err := runCopy(t, src, dst, mustPlatforms(t, tt.filter...))
				if err != nil {
					t.Fatal(err)
				}
				if res.Skipped {
					t.Fatal("expected a copy, got skipped")
				}
				if res.Digest == srcDigest {
					t.Error("filtered index has the same digest as the source")
				}
				if got := headDigest(t, dst); got != res.Digest {
					t.Errorf("target digest %s, want %s", got, res.Digest)
				}

				desc, im := targetIndex(t, dst)
				if desc.MediaType != mt || im.MediaType != mt {
					t.Errorf("target media type %q / %q, want %q", desc.MediaType, im.MediaType, mt)
				}

				kept := map[v1.Hash]bool{}
				var gotPlatforms []string
				for _, d := range im.Manifests {
					if !isAttestation(d) {
						kept[d.Digest] = true
						gotPlatforms = append(gotPlatforms, d.Platform.String())
					}
				}
				if strings.Join(gotPlatforms, ",") != strings.Join(tt.wantPlatforms, ",") {
					t.Errorf("kept platforms %v, want %v", gotPlatforms, tt.wantPlatforms)
				}

				// exactly one attestation per kept manifest, pointing at a kept manifest
				attestations := 0
				for _, d := range im.Manifests {
					if !isAttestation(d) {
						continue
					}
					attestations++
					ref, err := v1.NewHash(d.Annotations[dockerReferenceDigestAnnotation])
					if err != nil || !kept[ref] {
						t.Errorf("attestation %s points to a dropped manifest %q", d.Digest, d.Annotations[dockerReferenceDigestAnnotation])
					}
				}
				if attestations != len(tt.wantPlatforms) {
					t.Errorf("kept %d attestations, want %d", attestations, len(tt.wantPlatforms))
				}
			})
		}
	}
}

func TestCopyImagePlatformFilterNoMatch(t *testing.T) {
	reg := newTestRegistry(t)
	src, dst := reg.ref("src/app:v1"), reg.ref("dst/app:v1")
	pushIndex(t, src, buildIndex(t, types.OCIImageIndex, true, "linux/amd64", "linux/arm64"))

	for _, filter := range [][]string{{"linux/s390x"}, {"linux/arm/v7"}} {
		_, err := runCopy(t, src, dst, mustPlatforms(t, filter...))
		if err == nil {
			t.Fatalf("filter %v: expected an error", filter)
		}
		for _, want := range []string{filter[0], "available: [linux/amd64, linux/arm64]"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("filter %v: error %q does not contain %q", filter, err, want)
			}
		}
	}

	if _, err := remote.Head(mustParseRef(t, dst)); !isNotFound(err) {
		t.Errorf("expected no target to be written, got %v", err)
	}
}

func TestCopyImagePlatformFilterKeepsEverything(t *testing.T) {
	src, dst := newCopyRefs(t)
	srcDigest := pushIndex(t, src, buildIndex(t, types.DockerManifestList, true, "linux/amd64", "linux/arm64/v8"))

	res, err := runCopy(t, src, dst, mustPlatforms(t, "linux/amd64", "linux/arm64"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Digest != srcDigest || headDigest(t, dst) != srcDigest {
		t.Errorf("expected the unmodified source index %s to be copied, got %s", srcDigest, res.Digest)
	}
}

func TestFilterIndexKeepsNestedIndexes(t *testing.T) {
	nested := buildIndex(t, types.OCIImageIndex, false, "linux/arm64")
	idx := mutate.AppendManifests(buildIndex(t, types.OCIImageIndex, false, "linux/amd64", "linux/s390x"),
		mutate.IndexAddendum{Add: nested})

	filtered, err := filterIndex(testLogger(), idx, mustPlatforms(t, "linux/amd64"))
	if err != nil {
		t.Fatal(err)
	}
	im, err := filtered.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	nestedDigest, _ := nested.Digest()
	if len(im.Manifests) != 2 || im.Manifests[0].Platform.String() != "linux/amd64" || im.Manifests[1].Digest != nestedDigest {
		t.Errorf("expected linux/amd64 and the nested index to be kept, got %+v", im.Manifests)
	}

	// a nested index doesn't count as a match
	_, err = filterIndex(testLogger(), idx, mustPlatforms(t, "linux/arm64"))
	want := "no manifest matches platforms [linux/arm64], available: [linux/amd64, linux/s390x, 1 nested index(es)]"
	if err == nil || err.Error() != want {
		t.Errorf("got error %v, want %q", err, want)
	}
}

func TestFilterIndexKeepsManifestsWithoutPlatform(t *testing.T) {
	noPlatform, err := random.Image(32, 1)
	if err != nil {
		t.Fatal(err)
	}
	noPlatformDigest, _ := noPlatform.Digest()
	idx := mutate.AppendManifests(buildIndex(t, types.OCIImageIndex, true, "linux/amd64", "linux/s390x"),
		mutate.IndexAddendum{Add: noPlatform})
	if im, _ := idx.IndexManifest(); im.Manifests[len(im.Manifests)-1].Platform != nil {
		t.Fatal("test setup: expected the last manifest to have no platform")
	}

	logger, logs := captureLogger()
	filtered, err := filterIndex(logger, idx, mustPlatforms(t, "linux/amd64"))
	if err != nil {
		t.Fatal(err)
	}
	im, err := filtered.IndexManifest()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, d := range im.Manifests {
		switch {
		case isAttestation(d):
			got = append(got, "attestation")
		case d.Platform == nil:
			got = append(got, d.Digest.String())
		default:
			got = append(got, d.Platform.String())
		}
	}
	if want := "linux/amd64,attestation," + noPlatformDigest.String(); strings.Join(got, ",") != want {
		t.Errorf("kept %v, want %s", got, want)
	}
	if !strings.Contains(logs.String(), "level=warning") || !strings.Contains(logs.String(), noPlatformDigest.String()) {
		t.Errorf("expected a warning with digest %s, got %q", noPlatformDigest, logs.String())
	}

	// a manifest without platform doesn't count as a match
	_, err = filterIndex(testLogger(), idx, mustPlatforms(t, "linux/arm64"))
	want := "no manifest matches platforms [linux/arm64], available: [linux/amd64, linux/s390x, 1 manifest(s) without platform]"
	if err == nil || err.Error() != want {
		t.Errorf("got error %v, want %q", err, want)
	}
}

func TestCopyImagePlatformFilterKeepsSubject(t *testing.T) {
	src, dst := newCopyRefs(t)
	subjectImg, err := random.Image(32, 1)
	if err != nil {
		t.Fatal(err)
	}
	subject, err := partial.Descriptor(subjectImg)
	if err != nil {
		t.Fatal(err)
	}
	idx, ok := mutate.Subject(buildIndex(t, types.OCIImageIndex, true, "linux/amd64", "linux/arm64"), *subject).(v1.ImageIndex)
	if !ok {
		t.Fatal("mutate.Subject did not return an index")
	}
	srcDigest := pushIndex(t, src, idx)

	res, err := runCopy(t, src, dst, mustPlatforms(t, "linux/amd64"))
	if err != nil {
		t.Fatal(err)
	}
	if res.Digest == srcDigest {
		t.Fatal("expected a filtered index")
	}
	desc, im := targetIndex(t, dst)
	if desc.MediaType != types.OCIImageIndex || im.MediaType != types.OCIImageIndex {
		t.Errorf("target media type %q / %q, want %q", desc.MediaType, im.MediaType, types.OCIImageIndex)
	}
	if im.Subject == nil || im.Subject.Digest != subject.Digest || im.Subject.MediaType != subject.MediaType || im.Subject.Size != subject.Size {
		t.Errorf("target subject %+v, want %+v", im.Subject, subject)
	}
	if len(im.Manifests) != 2 {
		t.Errorf("target has %d manifests, want 2", len(im.Manifests))
	}
}

func TestCopyImageTargetHeadFailure(t *testing.T) {
	for _, status := range []int{http.StatusInternalServerError, http.StatusUnauthorized} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srcReg, dstReg := newTestRegistry(t), newTestRegistry(t)
			src, dst := srcReg.ref("src/app:v1"), dstReg.ref("dst/app:v1")
			srcDigest := pushIndex(t, src, buildIndex(t, types.OCIImageIndex, true, "linux/amd64", "linux/arm64"))

			// fail the target HEAD of copyImage (and its retries), which happens before the
			// source is fetched, but not the HEAD requests remote.WriteIndex makes afterwards
			var failedHeads atomic.Int64
			failWhile := func() bool {
				if srcReg.manifestGets.Load() > 0 {
					return false
				}
				failedHeads.Add(1)
				return true
			}
			dstReg.failHeadStatus.Store(int64(status))
			dstReg.failHeadWhile.Store(&failWhile)
			srcReg.resetCounters()

			logger, logs := captureLogger()
			res, err := copyImage(context.Background(), logger, src, dst, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			if failedHeads.Load() == 0 {
				t.Fatal("the target HEAD never failed")
			}
			if res.Skipped || res.Digest != srcDigest {
				t.Errorf("got %+v, want a copy of %s", res, srcDigest)
			}
			if got := headDigest(t, dst); got != srcDigest {
				t.Errorf("target digest %s, want %s", got, srcDigest)
			}
			targetIndex(t, dst)
			if !strings.Contains(logs.String(), "level=warning") || !strings.Contains(logs.String(), "copying without checking") {
				t.Errorf("expected a warning about the target HEAD failure, got %q", logs.String())
			}
		})
	}
}

func TestCopyImageSkipsUnchangedTarget(t *testing.T) {
	tests := []struct {
		name             string
		filter           []string
		failSourceHead   bool
		wantManifestGets int64 // source manifest GETs on the second run
	}{
		{name: "no filter uses HEAD only", wantManifestGets: 0},
		{name: "filter fetches only the index", filter: []string{"linux/amd64"}, wantManifestGets: 1},
		{name: "source without HEAD support falls back to GET", failSourceHead: true, wantManifestGets: 1},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srcReg, dstReg := newTestRegistry(t), newTestRegistry(t)
			src, dst := srcReg.ref("src/app:v1"), dstReg.ref("dst/app:v1")
			pushIndex(t, src, buildIndex(t, types.OCIImageIndex, true, "linux/amd64", "linux/arm64"))
			platforms := mustPlatforms(t, tt.filter...)

			first, err := runCopy(t, src, dst, platforms)
			if err != nil {
				t.Fatal(err)
			}
			if first.Skipped {
				t.Fatal("first copy was skipped")
			}

			srcReg.resetCounters()
			srcReg.failHead.Store(tt.failSourceHead)

			second, err := runCopy(t, src, dst, platforms)
			if err != nil {
				t.Fatal(err)
			}
			if !second.Skipped || second.Digest != first.Digest {
				t.Errorf("second copy: got %+v, want skipped with digest %s", second, first.Digest)
			}
			if got := srcReg.manifestGets.Load(); got != tt.wantManifestGets {
				t.Errorf("source manifest GETs: got %d, want %d", got, tt.wantManifestGets)
			}
			if got := srcReg.blobGets.Load(); got != 0 {
				t.Errorf("source blob GETs: got %d, want 0", got)
			}
		})
	}

	t.Run("single image", func(t *testing.T) {
		srcReg, dstReg := newTestRegistry(t), newTestRegistry(t)
		src, dst := srcReg.ref("src/app:v1"), dstReg.ref("dst/app:v1")
		img, _ := random.Image(64, 1)
		if err := remote.Write(mustParseRef(t, src), img); err != nil {
			t.Fatal(err)
		}
		if _, err := runCopy(t, src, dst, nil); err != nil {
			t.Fatal(err)
		}
		srcReg.resetCounters()
		res, err := runCopy(t, src, dst, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Skipped || srcReg.manifestGets.Load() != 0 {
			t.Errorf("got %+v with %d manifest GETs, want skipped with 0", res, srcReg.manifestGets.Load())
		}
	})
}

func TestCopyImageCopiesChangedTarget(t *testing.T) {
	t.Run("source tag moved", func(t *testing.T) {
		src, dst := newCopyRefs(t)
		pushIndex(t, src, buildIndex(t, types.OCIImageIndex, false, "linux/amd64", "linux/arm64"))
		if _, err := runCopy(t, src, dst, nil); err != nil {
			t.Fatal(err)
		}

		newDigest := pushIndex(t, src, buildIndex(t, types.OCIImageIndex, false, "linux/amd64", "linux/arm64"))
		res, err := runCopy(t, src, dst, nil)
		if err != nil {
			t.Fatal(err)
		}
		if res.Skipped {
			t.Fatal("changed source was skipped")
		}
		if got := headDigest(t, dst); got != newDigest {
			t.Errorf("target digest %s, want %s", got, newDigest)
		}
	})

	t.Run("platform filter changed", func(t *testing.T) {
		src, dst := newCopyRefs(t)
		pushIndex(t, src, buildIndex(t, types.OCIImageIndex, true, "linux/amd64", "linux/arm64", "linux/s390x"))
		first, err := runCopy(t, src, dst, mustPlatforms(t, "linux/amd64"))
		if err != nil {
			t.Fatal(err)
		}

		second, err := runCopy(t, src, dst, mustPlatforms(t, "linux/amd64", "linux/arm64"))
		if err != nil {
			t.Fatal(err)
		}
		if second.Skipped || second.Digest == first.Digest {
			t.Errorf("expected a new copy, got %+v (first %s)", second, first.Digest)
		}
		if _, im := targetIndex(t, dst); len(im.Manifests) != 4 {
			t.Errorf("target has %d manifests, want 4", len(im.Manifests))
		}
	})
}

func TestParsePlatforms(t *testing.T) {
	tests := []struct {
		spec    string
		want    v1.Platform
		wantErr bool
	}{
		{spec: "linux/amd64", want: v1.Platform{OS: "linux", Architecture: "amd64"}},
		{spec: "linux/arm64/v8", want: v1.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}},
		{spec: " linux/arm/v7 ", want: v1.Platform{OS: "linux", Architecture: "arm", Variant: "v7"}},
		{spec: "windows/amd64:10.0.17763.1234", want: v1.Platform{OS: "windows", Architecture: "amd64", OSVersion: "10.0.17763.1234"}},
		{spec: "", wantErr: true},
		{spec: "linux", wantErr: true},
		{spec: "/amd64", wantErr: true},
		{spec: "linux/arm64/v8/extra", wantErr: true},
	}

	for _, tt := range tests {
		got, err := parsePlatforms([]string{tt.spec})
		if tt.wantErr {
			if err == nil {
				t.Errorf("%q: expected an error, got %+v", tt.spec, got)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: unexpected error %s", tt.spec, err)
			continue
		}
		if len(got) != 1 || !got[0].Equals(tt.want) {
			t.Errorf("%q: got %+v, want %+v", tt.spec, got, tt.want)
		}
	}

	if got, err := parsePlatforms(nil); err != nil || len(got) != 0 {
		t.Errorf("nil specs: got %+v, %v", got, err)
	}
}

func TestPlatformMatches(t *testing.T) {
	tests := []struct {
		have string
		spec string
		want bool
	}{
		{"linux/arm64/v8", "linux/arm64", true},
		{"linux/arm64", "linux/arm64", true},
		{"linux/arm64", "linux/arm64/v8", true},
		{"linux/arm64/v9", "linux/arm64", true}, // a spec without variant matches any variant
		{"linux/arm64/v9", "linux/arm64/v8", false},
		{"linux/arm/v7", "linux/arm", true},
		{"linux/arm/v7", "linux/arm/v7", true},
		{"linux/arm/v6", "linux/arm/v7", false},
		{"linux/amd64", "linux/arm64", false},
		{"windows/amd64:10.0.17763.1234", "windows/amd64", true},
		{"windows/amd64:10.0.17763.1234", "windows/amd64:10.0.20348.1", false},
		{"unknown/unknown", "linux/amd64", false},
	}

	for _, tt := range tests {
		have, _ := v1.ParsePlatform(tt.have)
		want := mustPlatforms(t, tt.spec)
		if got := platformMatches(*have, want); got != tt.want {
			t.Errorf("%s matches %s: got %v, want %v", tt.have, tt.spec, got, tt.want)
		}
		if have.String() != tt.have || want[0].String() != tt.spec {
			t.Errorf("%s matches %s: platforms were modified to %s / %s", tt.have, tt.spec, have, want[0])
		}
	}
}

func TestPlatformConfig(t *testing.T) {
	oldConfig := config
	defer func() { config = oldConfig }()

	var cfg Config
	err := yaml.Unmarshal([]byte(`
platforms: ["linux/amd64"]
repositories:
  - name: redis
  - name: nginx
    platforms:
      - linux/amd64
      - linux/arm64
  - name: postgres
    platforms: []
`), &cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := validatePlatforms(cfg); err != nil {
		t.Fatalf("valid config rejected: %s", err)
	}

	// yaml.v2 decodes an unset key as nil and `[]` as an empty, non-nil slice
	if cfg.Repositories[0].Platforms != nil {
		t.Errorf("unset platforms should decode as nil, got %#v", cfg.Repositories[0].Platforms)
	}
	if cfg.Repositories[2].Platforms == nil || len(cfg.Repositories[2].Platforms) != 0 {
		t.Errorf("`platforms: []` should decode as an empty, non-nil slice, got %#v", cfg.Repositories[2].Platforms)
	}

	config = cfg
	if got := repositoryPlatforms(cfg.Repositories[0]); strings.Join(got, ",") != "linux/amd64" {
		t.Errorf("redis should use the top-level platforms, got %v", got)
	}
	if got := repositoryPlatforms(cfg.Repositories[1]); strings.Join(got, ",") != "linux/amd64,linux/arm64" {
		t.Errorf("nginx should use its own platforms, got %v", got)
	}
	if got := repositoryPlatforms(cfg.Repositories[2]); got == nil || len(got) != 0 {
		t.Errorf("postgres with `platforms: []` should copy all platforms, got %#v", got)
	}
	if p, err := parsePlatforms(repositoryPlatforms(cfg.Repositories[2])); err != nil || len(p) != 0 {
		t.Errorf("postgres with `platforms: []` should have no platform filter, got %v, %v", p, err)
	}

	config = Config{}
	if got := repositoryPlatforms(Repository{Name: "redis"}); len(got) != 0 {
		t.Errorf("expected no platform filter, got %v", got)
	}

	bad := Config{Platforms: []string{"linux"}}
	if err := validatePlatforms(bad); err == nil || !strings.Contains(err.Error(), "top-level") {
		t.Errorf("invalid top-level platform: got %v", err)
	}
	bad = Config{Repositories: []Repository{{Name: "redis", Platforms: []string{"linux/arm64/v8/x"}}}}
	if err := validatePlatforms(bad); err == nil || !strings.Contains(err.Error(), "redis") {
		t.Errorf("invalid repository platform: got %v", err)
	}
}

func TestIsNotFound(t *testing.T) {
	tests := []struct {
		err  error
		want bool
	}{
		{&transport.Error{StatusCode: http.StatusNotFound}, true},
		{&transport.Error{StatusCode: http.StatusBadRequest, Errors: []transport.Diagnostic{{Code: transport.ManifestUnknownErrorCode}}}, true},
		{&transport.Error{StatusCode: http.StatusBadRequest, Errors: []transport.Diagnostic{{Code: transport.NameUnknownErrorCode}}}, true},
		{&transport.Error{StatusCode: http.StatusUnauthorized}, false},
		{errors.New("connection refused"), false},
	}
	for _, tt := range tests {
		if got := isNotFound(tt.err); got != tt.want {
			t.Errorf("isNotFound(%v): got %v, want %v", tt.err, got, tt.want)
		}
	}
}
