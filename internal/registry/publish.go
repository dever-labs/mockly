package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// publishResult labels for the publishes_total metric.
const (
	publishCreated             = "created"
	publishUnchanged           = "unchanged"
	publishUnauthorized        = "unauthorized"
	publishForbidden           = "forbidden"
	publishInvalid             = "invalid"
	publishTooLarge            = "too_large"
	publishConflict            = "conflict"
	publishUpstreamConflict    = "upstream_conflict"
	publishUpstreamUnavailable = "upstream_unavailable"
	publishError               = "error"
)

func (s *Server) handlePublish(w http.ResponseWriter, r *http.Request) {
	result := s.publish(w, r)
	s.metrics.publishes.WithLabelValues(result).Inc()
}

// publish handles PUT /v1/packs/{namespace}/{name}/{tag} and returns the
// outcome label. Everything that can refuse the publish without looking at
// the upload does so before any of it is read.
func (s *Server) publish(w http.ResponseWriter, r *http.Request) string {
	t := s.requestToken(r)
	if t == nil {
		unauthorized(w, "publishing requires a token")
		return publishUnauthorized
	}
	ref, err := pathRef(r, true)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return publishInvalid
	}
	if !t.mayPublish(ref.Namespace) {
		writeError(w, http.StatusForbidden, fmt.Sprintf("token %q may not publish to namespace %q", t.name, ref.Namespace))
		return publishForbidden
	}
	if result := s.refuseUpstreamName(w, r, ref); result != "" {
		return result
	}
	if r.ContentLength > pack.MaxTarballBytes {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("pack is over the %d-byte limit", pack.MaxTarballBytes))
		return publishTooLarge
	}

	staged, digest, size, err := s.receiveUpload(w, r)
	if staged != "" {
		defer os.Remove(staged) //nolint:errcheck // best-effort; staging is emptied at startup
	}
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("pack is over the %d-byte limit", pack.MaxTarballBytes))
		return publishTooLarge
	case errors.Is(err, errUploadRead):
		writeError(w, http.StatusBadRequest, "reading upload: "+err.Error())
		return publishInvalid
	case err != nil:
		s.internalError(w, "storing upload", err)
		return publishError
	}

	manifest, existed, err := s.storeUpload(ref, staged, digest)
	switch {
	case errors.Is(err, errUpstreamName):
		writeError(w, http.StatusConflict, upstreamNameMessage(ref))
		return publishUpstreamConflict
	case errors.Is(err, pack.ErrVersionExists):
		writeError(w, http.StatusConflict, fmt.Sprintf("%s:%s is already published with different content; versions are immutable", ref.Repository(), ref.Tag))
		return publishConflict
	case errors.Is(err, pack.ErrInvalidPack):
		writeError(w, http.StatusBadRequest, err.Error())
		return publishInvalid
	case err != nil:
		s.internalError(w, "publishing", err)
		return publishError
	}

	status, result := http.StatusCreated, publishCreated
	if existed {
		status, result = http.StatusOK, publishUnchanged
	} else {
		s.log.Info("published", "pack", ref.Repository()+":"+ref.Tag, "token", t.name, "bytes", size, "sha256", digest)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Location", "/v1/packs/"+ref.Namespace+"/"+ref.Name+"/"+ref.Tag+"/manifest.json")
	w.WriteHeader(status)
	_, _ = w.Write(manifest)
	return result
}

// errUpstreamName marks a publish refused because the name belongs to the
// upstream registry.
var errUpstreamName = errors.New("pack name belongs to the upstream registry")

func upstreamNameMessage(ref pack.Reference) string {
	return fmt.Sprintf("%s is an upstream registry's pack (it exists on, or was mirrored from, the upstream), so it can't be published to here — publish under a name the upstream doesn't have", ref.Repository())
}

// refuseUpstreamName enforces that a name belongs to one side only. It
// answers the request and returns the outcome label if ref can't be
// published to here, or "" if the publish may go ahead:
//
//   - a name marked as the upstream's (seen there, or mirrored from it) is
//     refused with 409 — on any registry, mirror or not, so storage that was
//     once a mirror keeps the boundary;
//   - a name with locally published versions is local: accepted, and the
//     upstream is not asked;
//   - a name nothing is known about, on a mirror that would look it up
//     upstream, is checked there first: 409 if the upstream has it, and 503
//     if the upstream can't be asked — never a guess.
func (s *Server) refuseUpstreamName(w http.ResponseWriter, r *http.Request, ref pack.Reference) string {
	origin, err := s.packOrigin(ref)
	if err != nil {
		s.internalError(w, "reading pack origin", err)
		return publishError
	}
	if origin == originUnknown && s.mirror != nil {
		consults, err := s.mirror.consults(ref)
		if err != nil {
			s.internalError(w, "reading pack origin", err)
			return publishError
		}
		if consults {
			e, err := s.mirror.index(r.Context(), ref, upstreamRetryAfter)
			switch {
			case err != nil || e.state == upUnavailable:
				writeError(w, http.StatusServiceUnavailable, fmt.Sprintf(
					"can't confirm that %s is not a pack of the upstream registry, which is unavailable; try again later", ref.Repository()))
				return publishUpstreamUnavailable
			case e.state == upFound || e.state == upStale:
				if origin, err = s.claimForUpstream(ref); err != nil {
					s.internalError(w, "recording pack origin", err)
					return publishError
				}
			}
		}
	}
	if origin == originUpstream {
		writeError(w, http.StatusConflict, upstreamNameMessage(ref))
		return publishUpstreamConflict
	}
	return ""
}

// errUploadRead wraps a failure to read the request body (as opposed to
// writing it to storage).
var errUploadRead = errors.New("upload failed")

// idleDeadlineReader gives every read of an upload a fresh deadline, so a
// slow upload is fine and a stalled one is cut off.
type idleDeadlineReader struct {
	r  io.Reader
	rc *http.ResponseController
}

func (i idleDeadlineReader) Read(p []byte) (int, error) {
	_ = i.rc.SetReadDeadline(time.Now().Add(transferIdleTimeout))
	return i.r.Read(p)
}

// receiveUpload streams the request body into a file in the staging
// directory — never into memory, and never outside the storage directory —
// hashing it and enforcing the size cap as it arrives. It returns the staged
// file's path (to be removed by the caller whenever it is non-empty).
func (s *Server) receiveUpload(w http.ResponseWriter, r *http.Request) (path, digest string, size int64, err error) {
	s.metrics.uploads.Inc()
	defer s.metrics.uploads.Dec()

	f, err := os.CreateTemp(s.stagingDir(), "upload-*")
	if err != nil {
		return "", "", 0, err
	}
	path = f.Name()

	rc := http.NewResponseController(w)
	// The body is read on an idle timeout; once it is in, clear the read
	// deadline (it would otherwise fire during validation) and give the
	// response a fresh write deadline (the server's was set when the upload
	// began, however long ago that was).
	defer func() {
		_ = rc.SetReadDeadline(time.Time{})
		_ = rc.SetWriteDeadline(time.Now().Add(transferIdleTimeout))
	}()
	body := idleDeadlineReader{r: http.MaxBytesReader(w, r.Body, pack.MaxTarballBytes), rc: rc}
	h := sha256.New()
	size, err = io.Copy(io.MultiWriter(f, h), readErrorTagger{body})
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return path, "", size, err
	}
	return path, hex.EncodeToString(h.Sum(nil)), size, nil
}

// readErrorTagger marks errors from the reader with errUploadRead, so a
// failed copy can be told apart: the client's fault, or the disk's.
type readErrorTagger struct{ r io.Reader }

func (t readErrorTagger) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		var tooBig *http.MaxBytesError
		if !errors.As(err, &tooBig) {
			err = fmt.Errorf("%w: %w", errUploadRead, err)
		}
	}
	return n, err
}

// storeUpload validates the staged upload and publishes it as ref. The
// tarball is read into memory only here, under the storage lock, so
// concurrent uploads never hold more than one pack in memory between them.
// It returns the served manifest.json and whether the version already
// existed with identical content.
func (s *Server) storeUpload(ref pack.Reference, staged, digest string) (manifestJSON []byte, existed bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Again, now that nothing can change underneath: the name may have been
	// claimed for the upstream while the upload was arriving.
	origin, err := s.packOrigin(ref)
	if err != nil {
		return nil, false, err
	}
	if origin == originUpstream {
		return nil, false, errUpstreamName
	}
	ix, err := s.layout.ReadIndex(ref.Namespace, ref.Name)
	if err != nil {
		return nil, false, err
	}
	existed = ix.Find(ref.Tag) != nil

	body, err := os.ReadFile(staged) //nolint:gosec // our own staging file
	if err != nil {
		return nil, false, err
	}
	// What is published must be what was received, not merely what the
	// staging file holds by now.
	if sum := sha256.Sum256(body); hex.EncodeToString(sum[:]) != digest {
		return nil, false, fmt.Errorf("staged upload for %s:%s changed on disk (received sha256 %s)", ref.Repository(), ref.Tag, digest)
	}
	if _, err := s.layout.Publish(ref, body, s.now()); err != nil {
		return nil, false, err
	}
	s.summaries.invalidate()
	manifestJSON, err = os.ReadFile(s.layout.VersionFile(ref, ref.Tag, "manifest.json"))
	return manifestJSON, existed, err
}
