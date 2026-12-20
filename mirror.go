package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-github/v93/github"
	"github.com/ryanuber/go-glob"
	log "github.com/sirupsen/logrus"
)

const (
	dockerHub = "hub.docker.com"
	quay      = "quay.io"
	gcr       = "gcr.io"
	k8s       = "k8s.gcr.io"
)

var (
	PTransport = &http.Transport{Proxy: http.ProxyFromEnvironment}
	httpClient = &http.Client{Timeout: 10 * time.Second, Transport: PTransport}
)

// DockerTagsResponse is Docker Registry v2 compatible struct
type DockerTagsResponse struct {
	Count    int             `json:"count"`
	Next     *string         `json:"next"`
	Previous *string         `json:"previous"`
	Results  []RepositoryTag `json:"results"`
}

// QuayTagsResponse is Quay API v1 compatible struct
type QuayTagsResponse struct {
	HasAdditional bool            `json:"has_additional"`
	Page          int             `json:"page"`
	Tags          []RepositoryTag `json:"tags"`
}

// GCRTagsResponse is GCR API v2 compatible struct
type GCRTagsResponse struct {
	Name string   `json:"name"`
	Tags []string `json:"tags"`
}

// RepositoryTag is Docker, Quay, GCR API compatible struct, holding the individual
// tags for the requested repository
type RepositoryTag struct {
	Name         string    `json:"name"`
	LastUpdated  time.Time `json:"last_updated"`
	LastModified time.Time `json:"last_modified"`
}

type mirror struct {
	ecrManager ecrManager      // ECR manager, used to ensure the ECR repository exist
	log        *log.Entry      // logrus logger with the relevant custom fields
	repo       Repository      // repository the mirror
	remoteTags []RepositoryTag // list of remote repository tags (post filtering)
	platforms  []v1.Platform   // platforms to copy from image indexes, empty means all
}

const defaultSleepDuration time.Duration = 60 * time.Second

const (
	// defaultCopyTimeout is the deadline for copying a single tag, unless `copy_timeout` is configured
	defaultCopyTimeout = 30 * time.Minute
	// registryResponseHeaderTimeout bounds how long to wait for a registry to send response headers
	registryResponseHeaderTimeout = 60 * time.Second
	registryUserAgent             = "docker-mirror"
)

// registryTransport is shared by the source and target registry clients
var registryTransport = newRegistryTransport()

// newRegistryTransport clones remote.DefaultTransport (which uses ProxyFromEnvironment)
// and adds a response header timeout, so a stalled registry can't hang a copy forever
func newRegistryTransport() *http.Transport {
	t := remote.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = registryResponseHeaderTimeout
	return t
}

// copyTimeout returns the configured per-tag copy deadline, or the default
func copyTimeout() time.Duration {
	if config.CopyTimeout != nil {
		return time.Duration(*config.CopyTimeout)
	}
	return defaultCopyTimeout
}

func (m *mirror) setup(repo Repository) (err error) {
	m.log = log.WithField("full_repo", repo.Name)
	m.repo = repo
	// specific tag to mirror
	if strings.Contains(repo.Name, ":") {
		chunk := strings.SplitN(repo.Name, ":", 2)
		m.repo.Name = chunk[0]
		m.repo.MatchTags = []string{chunk[1]}
	}

	// platform filter, already validated at startup
	m.platforms, err = parsePlatforms(repositoryPlatforms(repo))
	if err != nil {
		return err
	}

	// fetch remote tags
	m.remoteTags, err = m.getRemoteTags()
	if err != nil {
		return err
	}

	m.filterTags()

	m.log = m.log.WithField("repo", m.repo.Name)
	m.log = m.log.WithField("num_tags", len(m.remoteTags))
	return nil
}

// filter tags by
//   - by matching tag name (with glob support)
//   - by exluding tag name (with glob support)
//   - by tag age
//   - by max number of tags to process
func (m *mirror) filterTags() {
	now := time.Now()
	res := make([]RepositoryTag, 0)

	for _, remoteTag := range m.remoteTags {
		// match tags, with glob
		if len(m.repo.MatchTags) > 0 {
			keep := false
			for _, tag := range m.repo.MatchTags {
				if !glob.Glob(tag, remoteTag.Name) {
					m.log.Debugf("Dropping tag '%s', it doesn't match glob pattern '%s'", remoteTag.Name, tag)
					continue
				}

				keep = true
			}

			if !keep {
				continue
			}
		}

		// filter all tags what should be ignored, with glob
		if len(m.repo.DropTags) > 0 {
			keep := true
			for _, tag := range m.repo.DropTags {
				if glob.Glob(tag, remoteTag.Name) {
					m.log.Debugf("Dropping tag '%s', its ignored by glob '%s'", remoteTag.Name, tag)
					keep = false
					break
				}
			}

			if !keep {
				continue
			}
		}

		// filter on tag age
		if m.repo.MaxTagAge != nil {
			dur := time.Duration(*m.repo.MaxTagAge)
			if now.Sub(remoteTag.LastUpdated) > dur {
				m.log.Debugf("Dropping tag '%s', its older than %s", remoteTag.Name, m.repo.MaxTagAge.String())
				continue
			}
		}

		res = append(res, remoteTag)
	}

	// limit list of tags to $n newest (sorted by age by default)
	if m.repo.MaxTags > 0 && len(res) > m.repo.MaxTags {
		m.log.Debugf("Dropping %d tags, only need %d newest", len(res)-m.repo.MaxTags, m.repo.MaxTags)
		res = res[:m.repo.MaxTags]
	}

	m.remoteTags = res
}

// return the name of repostiory, as it should be on the target
// this include any target repository prefix + the repository name in DockerHub
func (m *mirror) targetRepositoryName() string {
	if m.repo.TargetPrefix != nil {
		return fmt.Sprintf("%s%s", *m.repo.TargetPrefix, m.repo.Name)
	}

	return fmt.Sprintf("%s%s", config.Target.Prefix, m.repo.Name)
}

// return the full source image reference (registry/repository:tag) for the given tag
func (m *mirror) sourceReference(tag string) string {
	var repository string

	switch m.repo.Host {
	case dockerHub:
		repository = m.repo.Name
		if m.repo.PrivateRegistry != "" {
			repository = m.repo.PrivateRegistry + "/" + m.repo.Name
		}
	case quay:
		repository = quay + "/" + m.repo.Name
	case gcr:
		repository = gcr + "/" + m.repo.Name
	case k8s:
		repository = k8s + "/" + m.repo.Name
	}

	return fmt.Sprintf("%s:%s", repository, tag)
}

// return the full target image reference (registry/repository:tag) for the given tag
func (m *mirror) targetReference(tag string) string {
	return fmt.Sprintf("%s/%s:%s", config.Target.Registry, m.targetRepositoryName(), tag)
}

// remote options used to authenticate against the source registry
func (m *mirror) sourceRemoteOptions() []remote.Option {
	opts := []remote.Option{
		remote.WithTransport(registryTransport),
		remote.WithUserAgent(registryUserAgent),
	}

	if m.repo.Host == dockerHub && os.Getenv("DOCKERHUB_USER") != "" && os.Getenv("DOCKERHUB_PASSWORD") != "" {
		m.log.Info("Using docker hub credentials from environment")
		return append(opts, remote.WithAuth(&authn.Basic{
			Username: os.Getenv("DOCKERHUB_USER"),
			Password: os.Getenv("DOCKERHUB_PASSWORD"),
		}))
	}

	// falls back to anonymous access when no credentials are configured
	return append(opts, remote.WithAuthFromKeychain(authn.DefaultKeychain))
}

// remote options used to authenticate against the target registry,
// using the credentials from `docker login` (~/.docker/config.json and credential helpers)
func targetRemoteOptions() []remote.Option {
	return []remote.Option{
		remote.WithTransport(registryTransport),
		remote.WithUserAgent(registryUserAgent),
		remote.WithAuthFromKeychain(authn.DefaultKeychain),
	}
}

// annotations Docker BuildKit sets on attestation manifests inside an image index
const (
	dockerReferenceTypeAnnotation   = "vnd.docker.reference.type"
	dockerReferenceDigestAnnotation = "vnd.docker.reference.digest"
	dockerAttestationManifest       = "attestation-manifest"
)

// repositoryPlatforms returns the platform specs for the repository,
// falling back to the top-level `platforms` config when the repository doesn't set them.
// yaml decodes an unset key as nil and `platforms: []` as an empty, non-nil slice,
// so a repository with `platforms: []` copies all platforms, whatever the top-level value.
func repositoryPlatforms(repo Repository) []string {
	if repo.Platforms != nil {
		return repo.Platforms
	}
	return config.Platforms
}

// parsePlatforms parses platform specs such as "linux/amd64" or "linux/arm64/v8".
// Each spec needs at least an OS and an architecture.
func parsePlatforms(specs []string) ([]v1.Platform, error) {
	platforms := make([]v1.Platform, 0, len(specs))
	for _, spec := range specs {
		p, err := v1.ParsePlatform(spec)
		if err != nil {
			return nil, fmt.Errorf("invalid platform %q: %w", spec, err)
		}
		if p.OS == "" || p.Architecture == "" {
			return nil, fmt.Errorf("invalid platform %q: expected os/arch[/variant][:osversion]", spec)
		}
		platforms = append(platforms, *p)
	}
	return platforms, nil
}

// normalizePlatform returns a copy of p with "arm64" without a variant set to
// variant "v8", the way containerd normalizes it
func normalizePlatform(p v1.Platform) v1.Platform {
	if p.Architecture == "arm64" && p.Variant == "" {
		p.Variant = "v8"
	}
	return p
}

// platformMatches reports whether have satisfies any of the wanted specs.
// Fields missing from a spec are not compared, so "linux/arm" matches
// "linux/arm/v7", while "linux/arm/v7" only matches that exact variant.
// An index entry of "arm64" without a variant is treated as "arm64/v8", so
// "linux/arm64/v8" matches it, while "linux/arm64" matches any arm64 variant.
// have is normalized as a copy and not modified.
func platformMatches(have v1.Platform, want []v1.Platform) bool {
	have = normalizePlatform(have)
	for _, spec := range want {
		if have.Satisfies(spec) {
			return true
		}
	}
	return false
}

func isAttestation(desc v1.Descriptor) bool {
	return desc.Annotations[dockerReferenceTypeAnnotation] == dockerAttestationManifest
}

// filterIndex returns idx with only the manifests matching one of the platforms.
// Attestation manifests are kept when the manifest they describe is kept. Nested
// indexes and manifests without a platform are kept unchanged, but don't count as
// a match: when no manifest matches, an error is returned. When every manifest is
// kept, idx is returned as is, so the digest stays the same as the source.
// The media type and subject of idx are preserved.
func filterIndex(logger *log.Entry, idx v1.ImageIndex, platforms []v1.Platform) (v1.ImageIndex, error) {
	im, err := idx.IndexManifest()
	if err != nil {
		return nil, err
	}

	keptDigests := map[v1.Hash]bool{}
	matched, nested := 0, 0
	var noPlatform []v1.Hash
	var available []string
	seen := map[string]bool{}

	for _, desc := range im.Manifests {
		switch {
		case isAttestation(desc):
			continue
		case desc.MediaType.IsIndex():
			nested++
			keptDigests[desc.Digest] = true
		case desc.Platform == nil:
			noPlatform = append(noPlatform, desc.Digest)
			keptDigests[desc.Digest] = true
		default:
			if s := desc.Platform.String(); !seen[s] {
				seen[s] = true
				available = append(available, s)
			}
			if platformMatches(*desc.Platform, platforms) {
				matched++
				keptDigests[desc.Digest] = true
			}
		}
	}

	if matched == 0 {
		if nested > 0 {
			available = append(available, fmt.Sprintf("%d nested index(es)", nested))
		}
		if len(noPlatform) > 0 {
			available = append(available, fmt.Sprintf("%d manifest(s) without platform", len(noPlatform)))
		}
		return nil, fmt.Errorf("no manifest matches platforms [%s], available: [%s]",
			platformsString(platforms), strings.Join(available, ", "))
	}

	for _, d := range noPlatform {
		logger.Warnf("Keeping manifest %s, it has no platform to match against the platform filter", d)
	}

	keep := func(desc v1.Descriptor) bool {
		switch {
		case isAttestation(desc):
			ref, err := v1.NewHash(desc.Annotations[dockerReferenceDigestAnnotation])
			return err == nil && keptDigests[ref]
		case desc.MediaType.IsIndex(), desc.Platform == nil:
			return true
		default:
			return platformMatches(*desc.Platform, platforms)
		}
	}

	removed := 0
	for _, desc := range im.Manifests {
		if !keep(desc) {
			removed++
		}
	}
	if removed == 0 {
		return idx, nil
	}

	// mutate keeps the base index media type, both for MediaType() and the
	// mediaType field in the manifest, so OCI stays OCI and Docker stays Docker
	filtered := mutate.RemoveManifests(idx, func(desc v1.Descriptor) bool { return !keep(desc) })

	// RemoveManifests drops the subject of the source index, so set it again.
	// mutate.Subject wraps the index without changing its media type.
	if im.Subject != nil {
		withSubject, ok := mutate.Subject(filtered, *im.Subject).(v1.ImageIndex)
		if !ok {
			return nil, fmt.Errorf("failed to set the subject on the filtered index")
		}
		filtered = withSubject
	}
	return filtered, nil
}

func platformsString(platforms []v1.Platform) string {
	s := make([]string, len(platforms))
	for i, p := range platforms {
		s[i] = p.String()
	}
	return strings.Join(s, ", ")
}

// isNotFound reports whether err is a registry "manifest or repository does not exist" error
func isNotFound(err error) bool {
	var terr *transport.Error
	if !errors.As(err, &terr) {
		return false
	}
	if terr.StatusCode == http.StatusNotFound {
		return true
	}
	for _, d := range terr.Errors {
		if d.Code == transport.ManifestUnknownErrorCode || d.Code == transport.NameUnknownErrorCode {
			return true
		}
	}
	return false
}

// copyResult is the outcome of copyImage
type copyResult struct {
	Skipped bool    // the target already had the manifest, nothing was written
	Digest  v1.Hash // digest of the manifest at the target
}

// copyImage copies the image or image index at src to dst, registry to registry.
//
// Image indexes (multi-arch manifest lists) are copied with all platforms, or only
// the given platforms when set. Single images are copied as they are, even when
// platforms are set.
//
// When the target already has the manifest that would be written, the copy is
// skipped. Without a platform filter this is decided with HEAD requests only,
// which don't count against the Docker Hub pull limit.
func copyImage(ctx context.Context, logger *log.Entry, src, dst string, platforms []v1.Platform, srcOpts, dstOpts []remote.Option) (copyResult, error) {
	srcRef, err := name.ParseReference(src)
	if err != nil {
		return copyResult{}, fmt.Errorf("invalid source reference %q: %w", src, err)
	}

	dstRef, err := name.ParseReference(dst)
	if err != nil {
		return copyResult{}, fmt.Errorf("invalid target reference %q: %w", dst, err)
	}

	srcOptions := append([]remote.Option{remote.WithContext(ctx)}, srcOpts...)
	dstOptions := append([]remote.Option{remote.WithContext(ctx)}, dstOpts...)

	// digest currently at the target, if any
	var targetDigest *v1.Hash
	if desc, err := remote.Head(dstRef, dstOptions...); err == nil {
		targetDigest = &desc.Digest
	} else if !isNotFound(err) {
		logger.Warnf("Target HEAD failed, copying without checking whether the target is up to date: %s", err)
	}

	upToDate := func(d v1.Hash) bool { return targetDigest != nil && *targetDigest == d }

	// without a filter the target digest equals the source digest, so HEAD is enough
	if len(platforms) == 0 && targetDigest != nil {
		desc, err := remote.Head(srcRef, srcOptions...)
		if err != nil {
			logger.Debugf("Source HEAD failed, falling back to GET: %s", err)
		} else if upToDate(desc.Digest) {
			return copyResult{Skipped: true, Digest: desc.Digest}, nil
		}
	}

	desc, err := remote.Get(srcRef, srcOptions...)
	if err != nil {
		return copyResult{}, fmt.Errorf("failed to get source %q: %w", src, err)
	}

	switch {
	case desc.MediaType.IsIndex():
		idx, err := desc.ImageIndex()
		if err != nil {
			return copyResult{}, fmt.Errorf("failed to read source index %q: %w", src, err)
		}
		if len(platforms) > 0 {
			if idx, err = filterIndex(logger, idx, platforms); err != nil {
				return copyResult{}, fmt.Errorf("failed to filter source index %q: %w", src, err)
			}
		}
		digest, err := idx.Digest()
		if err != nil {
			return copyResult{}, fmt.Errorf("failed to compute index digest for %q: %w", src, err)
		}
		if upToDate(digest) {
			return copyResult{Skipped: true, Digest: digest}, nil
		}
		return copyResult{Digest: digest}, remote.WriteIndex(dstRef, idx, dstOptions...)
	case desc.MediaType.IsImage():
		if len(platforms) > 0 {
			logger.Debugf("Source is a single image, copying it as is despite the platform filter")
		}
		if upToDate(desc.Digest) {
			return copyResult{Skipped: true, Digest: desc.Digest}, nil
		}
		img, err := desc.Image()
		if err != nil {
			return copyResult{}, fmt.Errorf("failed to read source image %q: %w", src, err)
		}
		return copyResult{Digest: desc.Digest}, remote.Write(dstRef, img, dstOptions...)
	default:
		return copyResult{}, fmt.Errorf("unsupported media type %q for %q", desc.MediaType, src)
	}
}

func (m *mirror) work() {
	m.log.Debugf("Starting work")

	if err := m.ecrManager.ensure(m.targetRepositoryName()); err != nil {
		log.Errorf("Failed to create ECR repo %s: %s", m.targetRepositoryName(), err)
		return
	}

	timeout := copyTimeout()

	for _, tag := range m.remoteTags {
		tagLog := m.log.WithField("tag", tag.Name)
		tagLog.Info("Start mirror tag")

		src := m.sourceReference(tag.Name)
		dst := m.targetReference(tag.Name)

		tagLog.Infof("Starting copy of %s to %s", src, dst)
		start := time.Now()

		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		res, err := copyImage(ctx, tagLog, src, dst, m.platforms, m.sourceRemoteOptions(), targetRemoteOptions())
		cancel()
		if err != nil {
			tagLog.Errorf("Failed to copy image: %s", err)
			continue
		}

		if res.Skipped {
			tagLog.Infof("Target already up to date (digest %s), skipping", res.Digest)
			continue
		}

		tagLog.Infof("Completed copy in %s", time.Since(start))
		tagLog.Info("Successfully mirrored image")
	}

	m.log.Info("Repository mirror completed")
}

// get the remote tags from the remote compatible registry.
// read out the image tag and when it was updated, and sort by the updated time if applicable
func (m *mirror) getRemoteTags() ([]RepositoryTag, error) {
	if m.repo.RemoteTagSource == "github" {
		client, err := github.NewClient(github.WithTimeout(30 * time.Second))
		if err != nil {
			return nil, err
		}

		limit, err := strconv.Atoi(m.repo.RemoteTagConfig["num_releases"])
		if err != nil {
			return nil, fmt.Errorf("Invalid/missing int value for remote_tag_config -> num_releases")
		}

		remoteTags, _, err := client.Repositories.ListTags(context.Background(), m.repo.RemoteTagConfig["owner"], m.repo.RemoteTagConfig["repo"], &github.ListOptions{PerPage: limit})
		if err != nil {
			return nil, err
		}

		var allTags []RepositoryTag
		for _, tag := range remoteTags {
			allTags = append(allTags, RepositoryTag{
				Name: strings.TrimPrefix(tag.GetName(), "v"),
			})
		}

		return allTags, nil
	}

	// Get tags information from Docker Hub, Quay, GCR or k8s.gcr.io.
	var url string
	fullRepoName := m.repo.Name
	token := ""

	switch m.repo.Host {
	case dockerHub:
		if !strings.Contains(fullRepoName, "/") {
			fullRepoName = "library/" + m.repo.Name
		}

		if os.Getenv("DOCKERHUB_USER") != "" && os.Getenv("DOCKERHUB_PASSWORD") != "" {
			m.log.Info("Getting tags using docker hub credentials from environment")

			message, err := json.Marshal(map[string]string{
				"username": os.Getenv("DOCKERHUB_USER"),
				"password": os.Getenv("DOCKERHUB_PASSWORD"),
			})

			if err != nil {
				return nil, err
			}

			resp, err := http.Post("https://hub.docker.com/v2/users/login/", "application/json", bytes.NewBuffer(message))
			if err != nil {
				return nil, err
			}

			var result map[string]interface{}

			json.NewDecoder(resp.Body).Decode(&result)
			token = result["token"].(string)
		}

		url = fmt.Sprintf("https://registry.hub.docker.com/v2/repositories/%s/tags/?page_size=2048", fullRepoName)
	case quay:
		url = fmt.Sprintf("https://quay.io/api/v1/repository/%s/tag", fullRepoName)
	case gcr:
		url = fmt.Sprintf("https://gcr.io/v2/%s/tags/list", fullRepoName)
	case k8s:
		url = fmt.Sprintf("https://k8s.gcr.io/v2/%s/tags/list", fullRepoName)
	}

	var allTags []RepositoryTag

search:
	for {
		var (
			err     error
			res     *http.Response
			req     *http.Request
			retries int = 5
		)

		for retries > 0 {
			req, err = http.NewRequest("GET", url, nil)
			if err != nil {
				return nil, err
			}

			if token != "" {
				req.Header.Set("Authorization", fmt.Sprintf("JWT %s", token))
			}

			res, err = httpClient.Do(req)

			if err != nil {
				m.log.Warning(err.Error())
				m.log.Warningf("Failed to get %s, retrying", url)
				retries--
			} else if res.StatusCode == 429 {
				sleepTime := getSleepTime(res.Header.Get("X-RateLimit-Reset"), time.Now())
				m.log.Infof("Rate limited on %s, sleeping for %s", url, sleepTime)
				time.Sleep(sleepTime)
				retries--
			} else if res.StatusCode < 200 || res.StatusCode >= 300 {
				m.log.Warningf("Get %s failed with %d, retrying", url, res.StatusCode)
				retries--
			} else {
				break
			}

		}

		if err != nil {
			return nil, err
		}
		defer res.Body.Close()

		dc := json.NewDecoder(res.Body)

		switch m.repo.Host {
		case dockerHub:
			var tags DockerTagsResponse
			if err = dc.Decode(&tags); err != nil {
				return nil, err
			}

			allTags = append(allTags, tags.Results...)
			if tags.Next == nil {
				break search
			}

			url = *tags.Next
		case quay:
			var tags QuayTagsResponse
			if err := dc.Decode(&tags); err != nil {
				return nil, err
			}
			allTags = append(allTags, tags.Tags...)
			break search
		case gcr:
			var tags GCRTagsResponse
			if err := dc.Decode(&tags); err != nil {
				return nil, err
			}
			for _, tag := range tags.Tags {
				allTags = append(allTags, RepositoryTag{
					Name: tag,
				})
			}
			break search
		case k8s:
			var tags GCRTagsResponse
			if err := dc.Decode(&tags); err != nil {
				return nil, err
			}
			for _, tag := range tags.Tags {
				allTags = append(allTags, RepositoryTag{
					Name: tag,
				})
			}
			break search
		}
	}

	// sort the tags by updated/modified time if applicable, newest first
	switch m.repo.Host {
	case dockerHub:
		sort.Slice(allTags, func(i, j int) bool {
			return allTags[i].LastUpdated.After(allTags[j].LastUpdated)
		})
	case quay:
		sort.Slice(allTags, func(i, j int) bool {
			return allTags[i].LastModified.After(allTags[j].LastModified)
		})
	}

	return allTags, nil
}

func getSleepTime(rateLimitReset string, now time.Time) time.Duration {
	rateLimitResetInt, err := strconv.ParseInt(rateLimitReset, 10, 64)

	if err != nil {
		return defaultSleepDuration
	}

	sleepTime := time.Unix(rateLimitResetInt, 0)
	calculatedSleepTime := sleepTime.Sub(now)

	if calculatedSleepTime < (0 * time.Second) {
		return 0 * time.Second
	}

	return calculatedSleepTime
}
