package registry

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/dever-labs/mockly/internal/pack"
)

// publishResult labels for the publishes_total metric.
const (
	publishCreated             = "created"
	publishUnchanged           = "unchanged"
	publishRepaired            = "repaired" // 200: the published bytes put a damaged version back
	publishUnauthorized        = "unauthorized"
	publishForbidden           = "forbidden"
	publishInvalid             = "invalid"
	publishTooLarge            = "too_large"
	publishConflict            = "conflict"
	publishUpstreamConflict    = "upstream_conflict"
	publishUpstreamUnavailable = "upstream_unavailable"
	publishThrottled           = "throttled"            // 429: no upload slot
	publishTimeout             = "timeout"              // 408: stalled, too slow or too long
	publishInsufficientStorage = "insufficient_storage" // 507: below min_free_bytes
	publishQuota               = "quota"                // 507 or 400: a configured cap
	publishStorageUnavailable  = "storage_unavailable"  // 503: storage can't be written
	publishShutdown            = "shutdown"             // 503: the server is stopping
	publishError               = "error"
)

func (s *Server) handlePublish(w http.ResponseWriter, r *http.Request) {
	result := s.publish(w, r)
	s.metrics.publishes.WithLabelValues(result).Inc()
}

// publish handles PUT /v1/packs/{namespace}/{name}/{tag} and returns the
// outcome label. Everything that can refuse the publish without looking at
// the upload does so before any of it is read — which, for a client that
// sends "Expect: 100-continue" (mockly does), is before any of it is sent.
func (s *Server) publish(w http.ResponseWriter, r *http.Request) string {
	t := s.requestToken(r)
	if t == nil {
		s.unauthorizedRequest(w, r, "publishing requires a token")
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
	if r.ContentLength > pack.MaxTarballBytes {
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("pack is over the %d-byte limit", pack.MaxTarballBytes))
		return publishTooLarge
	}
	if s.receiving.isClosing() {
		return s.refuseShuttingDown(w)
	}

	// One slot per publish, from here until it is stored: what bounds the
	// uploads in progress, and the validations running, at any moment.
	release, exhausted := s.slots.acquire(t.name)
	if exhausted != "" {
		s.metrics.throttled.WithLabelValues(exhausted).Inc()
		w.Header().Set("Retry-After", retryAfterBusy)
		msg := fmt.Sprintf("too many uploads in progress (the registry takes %d at a time); try again shortly", s.cfg.maxUploads())
		if exhausted == "token" {
			msg = fmt.Sprintf("too many uploads in progress for token %q (%d at a time per token); try again shortly", t.name, s.cfg.maxUploadsPerToken())
		}
		writeError(w, http.StatusTooManyRequests, msg)
		return publishThrottled
	}
	defer release()
	s.metrics.uploads.Inc()
	defer s.metrics.uploads.Dec()

	// What the upload will need on the volume while it is in flight: its
	// declared size, or the most a pack can be when it doesn't say.
	need := r.ContentLength
	if need < 0 {
		need = pack.MaxTarballBytes
	}
	if result := s.refuseForStorage(w, ref, need); result != "" {
		return result
	}
	s.spaceReserved.Add(need)
	// In this order: the bytes stop being "reserved" only once the next
	// look at the volume will see them as used.
	defer s.spaceReserved.Add(-need)
	defer s.probe.expire()

	if result := s.refuseUpstreamName(w, r, ref); result != "" {
		return result
	}

	staged, digest, size, err := s.receiveUpload(w, r)
	if staged != "" {
		defer os.Remove(staged) //nolint:errcheck // best-effort; staging is emptied at startup
	}
	var tooBig *http.MaxBytesError
	switch {
	case err == nil:
	case errors.As(err, &tooBig):
		writeError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("pack is over the %d-byte limit", pack.MaxTarballBytes))
		return publishTooLarge
	case errors.Is(err, errShuttingDown):
		s.metrics.aborted.WithLabelValues("upload", "shutdown").Inc()
		return s.refuseShuttingDown(w)
	case errors.Is(err, errUploadIdle), errors.Is(err, errTooSlow), errors.Is(err, errUploadTooLong):
		reason := "idle"
		switch {
		case errors.Is(err, errTooSlow):
			reason = "slow"
		case errors.Is(err, errUploadTooLong):
			reason = "duration"
		}
		s.metrics.aborted.WithLabelValues("upload", reason).Inc()
		s.log.Warn("upload cut off", "pack", ref.Repository()+":"+ref.Tag, "token", t.name, "reason", reason, "bytes", size)
		w.Header().Set("Connection", "close")
		writeError(w, http.StatusRequestTimeout, "upload cut off: "+err.Error())
		return publishTimeout
	case errors.Is(err, errUploadRead):
		writeError(w, http.StatusBadRequest, "reading upload: "+err.Error())
		return publishInvalid
	case storageUnusable(err):
		s.log.Error("storing upload", "err", err)
		writeError(w, http.StatusInsufficientStorage, "the registry is out of storage space")
		return publishInsufficientStorage
	default:
		s.internalError(w, "storing upload", err)
		return publishError
	}

	manifest, existed, repaired, err := s.storeUpload(ref, staged, digest, size)
	switch {
	case err == nil:
	case errors.Is(err, errUpstreamName):
		writeError(w, http.StatusConflict, upstreamNameMessage(ref))
		return publishUpstreamConflict
	case errors.Is(err, pack.ErrVersionRemoved):
		msg := fmt.Sprintf("%s:%s was removed from this registry and can never be published again; publish another version", ref.Repository(), ref.Tag)
		if removed := (*pack.RemovedError)(nil); errors.As(err, &removed) && removed.Reason != "" {
			msg += " (removed: " + removed.Reason + ")"
		}
		writeError(w, http.StatusConflict, msg)
		return publishConflict
	case errors.Is(err, pack.ErrVersionExists):
		writeError(w, http.StatusConflict, fmt.Sprintf("%s:%s is already published with different content; versions are immutable", ref.Repository(), ref.Tag))
		return publishConflict
	case errors.Is(err, errTooManyVersions):
		writeError(w, http.StatusBadRequest, err.Error())
		return publishQuota
	case errors.Is(err, errQuota):
		writeError(w, http.StatusInsufficientStorage, err.Error())
		return publishQuota
	case errors.Is(err, pack.ErrInvalidPack):
		writeError(w, http.StatusBadRequest, err.Error())
		return publishInvalid
	case storageUnusable(err):
		s.log.Error("publishing", "pack", ref.Repository()+":"+ref.Tag, "err", err)
		writeError(w, http.StatusInsufficientStorage, "the registry is out of storage space")
		return publishInsufficientStorage
	default:
		s.internalError(w, "publishing", err)
		return publishError
	}

	status, result := http.StatusCreated, publishCreated
	switch {
	case repaired:
		status, result = http.StatusOK, publishRepaired
		s.log.Warn("repaired damaged version", "pack", ref.Repository()+":"+ref.Tag, "token", t.name, "bytes", size, "sha256", digest)
	case existed:
		status, result = http.StatusOK, publishUnchanged
	default:
		s.log.Info("published", "pack", ref.Repository()+":"+ref.Tag, "token", t.name, "bytes", size, "sha256", digest)
	}
	// The response's write deadline starts now (statusWriter gives every
	// write a fresh one) — not when the upload ended, however long the
	// store then took.
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Location", "/v1/packs/"+ref.Namespace+"/"+ref.Name+"/"+ref.Tag+"/manifest.json")
	w.WriteHeader(status)
	_, _ = w.Write(manifest)
	return result
}

// refuseShuttingDown answers a publish the stopping server won't take. The
// client retries (mockly does, honouring Retry-After) and reaches the next
// instance.
func (s *Server) refuseShuttingDown(w http.ResponseWriter) string {
	w.Header().Set("Retry-After", retryAfterBusy)
	w.Header().Set("Connection", "close")
	writeError(w, http.StatusServiceUnavailable, "the registry is shutting down; try again shortly")
	return publishShutdown
}

// errTooManyVersions is wrapped by the refusal of a publish to a pack that
// is at max_versions_per_pack.
var errTooManyVersions = errors.New("too many versions")

// tooManyVersions returns an error wrapping errTooManyVersions if ref's
// pack can't take another version.
func (s *Server) tooManyVersions(ref pack.Reference) error {
	limit := s.cfg.MaxVersionsPerPack
	if limit <= 0 {
		return nil
	}
	if sum, ok := s.summaries.find(ref.Repository()); ok && sum.Versions >= limit {
		return fmt.Errorf("%w: %s has %d versions, the most this registry keeps per pack (max_versions_per_pack)", errTooManyVersions, ref.Repository(), sum.Versions)
	}
	return nil
}

// refuseForStorage refuses a publish the storage can't take, before any of
// it is read: the volume can't be written (503), has less free space than
// min_free_bytes plus what uploads already in flight will need (507), or a
// configured quota would be exceeded (507 for the byte quotas, 400 for the
// version cap). It answers the request and returns the outcome label, or ""
// if the publish may go ahead. A version that is already stored is let
// through: it can only turn out to be a no-op or a conflict.
func (s *Server) refuseForStorage(w http.ResponseWriter, ref pack.Reference, need int64) string {
	st := s.storageStatus()
	switch {
	case st.readErr != nil || st.writeErr != nil:
		err := st.writeErr
		if st.readErr != nil {
			err = st.readErr
		}
		s.log.Error("refusing a publish: storage is not writable", "storage", s.cfg.Storage, "err", err)
		writeError(w, http.StatusServiceUnavailable, "the registry's storage is not writable; it is serving reads only")
		return publishStorageUnavailable
	case st.spaceKnown && s.cfg.minFreeBytes() > 0:
		reserved := s.spaceReserved.Load()
		if required := s.cfg.minFreeBytes() + uint64(reserved) + uint64(need); st.free < required { //nolint:gosec // never negative
			s.log.Error("refusing a publish: storage is low on space", "storage", s.cfg.Storage, "free_bytes", st.free,
				"min_free_bytes", s.cfg.minFreeBytes(), "reserved_bytes", reserved, "upload_bytes", need)
			writeError(w, http.StatusInsufficientStorage, fmt.Sprintf(
				"the registry is low on storage space (%d bytes free; it keeps %d free and needs %d for this upload and the %d bytes of uploads in progress)",
				st.free, s.cfg.minFreeBytes(), need, reserved))
			return publishInsufficientStorage
		}
	}
	if s.versionComplete(ref) {
		return ""
	}
	if err := s.tooManyVersions(ref); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return publishQuota
	}
	// A look, not a reservation: the exact check is made when the version
	// is stored, by which time its real size is known.
	if err := s.usage.fits(ref.Namespace, max(need, 0)); err != nil {
		writeError(w, http.StatusInsufficientStorage, err.Error())
		return publishQuota
	}
	return ""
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
//     upstream, is checked there first — with a fresh request, never a
//     cached answer, since "the upstream had no such pack a few seconds
//     ago" is exactly the window in which it may have gained one: 409 if
//     the upstream has it, and 503 if the upstream can't be asked — never a
//     guess.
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
			e, err := s.mirror.index(r.Context(), ref, lookupFresh)
			switch {
			case err != nil || e.state == upUnavailable || e.state == upThrottled:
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

// Why an upload's body could not be read to its end.
var (
	// errUploadRead wraps a failure to read the request body (as opposed to
	// writing it to storage): the client's side of the connection.
	errUploadRead = errors.New("upload failed")
	// errUploadIdle: no byte arrived for the idle timeout.
	errUploadIdle = errors.New("no data received for too long")
	// errUploadTooLong: the upload ran past max_upload_duration.
	errUploadTooLong = errors.New("the upload took longer than the registry allows")
)

// uploadBody is the body of a publish being received. It holds the client
// to the transfer rules — every read gets a fresh deadline (a stalled upload
// is cut off), the whole upload has a wall-clock limit, and one that keeps
// moving but below the minimum rate is cut off too — and it can be
// interrupted from outside, by a shutdown. Errors are told apart by cause:
// errShuttingDown, errUploadIdle, errUploadTooLong, errTooSlow, a
// *http.MaxBytesError (over the size cap), or errUploadRead for anything
// else the connection did.
type uploadBody struct {
	r     io.Reader
	rc    *http.ResponseController
	rules timings
	// deadline is when the upload must be over (zero: no limit).
	deadline    time.Time
	interrupted atomic.Bool

	// waited and moved: see statusWriter.
	waited time.Duration
	moved  int64
}

// interrupt makes the read in progress, and every later one, fail with
// errShuttingDown. It may be called from another goroutine.
func (b *uploadBody) interrupt() {
	b.interrupted.Store(true)
	_ = b.rc.SetReadDeadline(time.Unix(1, 0))
}

func (b *uploadBody) Read(p []byte) (int, error) {
	if b.interrupted.Load() {
		return 0, errShuttingDown
	}
	start := time.Now()
	until := start.Add(b.rules.idle)
	if !b.deadline.IsZero() {
		if !start.Before(b.deadline) {
			return 0, errUploadTooLong
		}
		if b.deadline.Before(until) {
			until = b.deadline
		}
	}
	_ = b.rc.SetReadDeadline(until)
	if b.interrupted.Load() {
		// interrupt ran between the check above and the deadline just set,
		// which undid its own.
		_ = b.rc.SetReadDeadline(time.Unix(1, 0))
	}
	n, err := b.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		var tooBig *http.MaxBytesError
		switch {
		case b.interrupted.Load():
			err = errShuttingDown
		case errors.As(err, &tooBig):
		case errors.Is(err, os.ErrDeadlineExceeded) && !b.deadline.IsZero() && !time.Now().Before(b.deadline):
			err = errUploadTooLong
		case errors.Is(err, os.ErrDeadlineExceeded):
			err = fmt.Errorf("%w (%s)", errUploadIdle, b.rules.idle)
		default:
			err = fmt.Errorf("%w: %w", errUploadRead, err)
		}
		return n, err
	}
	if b.rules.minRate > 0 {
		b.moved += int64(n)
		if took := time.Since(start); took >= time.Millisecond {
			b.waited += took
		}
		if b.waited >= b.rules.rateWindow {
			if float64(b.moved) < float64(b.rules.minRate)*b.waited.Seconds() {
				return n, fmt.Errorf("%w: %d bytes in %s, below the registry's minimum of %d bytes per second",
					errTooSlow, b.moved, b.waited.Round(time.Millisecond), b.rules.minRate)
			}
			b.waited, b.moved = 0, 0
		}
	}
	return n, err
}

// receiveUpload streams the request body into a file in the staging
// directory — never into memory, and never outside the storage directory —
// hashing it and enforcing the size cap and the transfer rules as it
// arrives. It returns the staged file's path (to be removed by the caller
// whenever it is non-empty).
func (s *Server) receiveUpload(w http.ResponseWriter, r *http.Request) (path, digest string, size int64, err error) {
	// Normally there since startup; not if the server started on a full
	// volume that has space again by now.
	if err := os.MkdirAll(s.stagingDir(), 0o700); err != nil {
		return "", "", 0, err
	}
	f, err := os.CreateTemp(s.stagingDir(), "upload-*")
	if err != nil {
		return "", "", 0, err
	}
	path = f.Name()

	rc := http.NewResponseController(w)
	body := &uploadBody{r: http.MaxBytesReader(w, r.Body, pack.MaxTarballBytes), rc: rc, rules: s.rules}
	if s.rules.maxUpload > 0 {
		body.deadline = time.Now().Add(s.rules.maxUpload)
	}
	if !s.receiving.add(body) {
		f.Close() //nolint:errcheck,gosec // nothing was written
		return path, "", 0, errShuttingDown
	}
	h := sha256.New()
	size, err = io.Copy(io.MultiWriter(f, h), body)
	s.receiving.remove(body)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		// Whatever of the body is still to come is not waited for.
		_ = rc.SetReadDeadline(time.Unix(1, 0))
		return path, "", size, err
	}
	// The body is in. Clear the read deadline: it would otherwise fire
	// while the upload is being validated and stored, which net/http takes
	// for the client going away.
	_ = rc.SetReadDeadline(time.Time{})
	return path, hex.EncodeToString(h.Sum(nil)), size, nil
}

// storeUpload validates the staged upload — as a stream, from the file —
// and publishes it as ref, under that pack's lock only: publishes to
// different packs don't wait for each other. It returns the served
// manifest.json and whether the version already existed with identical
// content (in which case nothing stored has changed).
func (s *Server) storeUpload(ref pack.Reference, staged, digest string, size int64) (manifestJSON []byte, existed, repaired bool, err error) {
	defer s.packs.lock(ref.Repository())()

	// Again, now that nothing can change underneath: the name may have been
	// claimed for the upstream while the upload was arriving.
	origin, err := s.packOrigin(ref)
	if err != nil {
		return nil, false, false, err
	}
	if origin == originUpstream {
		return nil, false, false, errUpstreamName
	}
	indexPath := s.layout.VersionFile(ref, "", "")
	// A version a reconcile found damaged is put back by a publish of its
	// published bytes (PublishFile refuses any other bytes for it).
	damagedKey := ref.Repository() + ":" + ref.Tag
	_, damaged := s.damaged.Load(damagedKey)
	existed = s.versionComplete(ref)
	_, tarballErr := os.Stat(s.layout.VersionFile(ref, ref.Tag, pack.TarballName))
	hadTarball := tarballErr == nil
	stored := func(bool) {}
	if !existed {
		if err := s.tooManyVersions(ref); err != nil {
			return nil, false, false, err
		}
	}
	reserve := size
	if hadTarball {
		reserve = 0
		if damaged {
			// The damaged file is counted; the restored one replaces it.
			reserve = size - fileSize(s.layout.VersionFile(ref, ref.Tag, pack.TarballName))
		}
	}
	if reserve != 0 {
		if stored, err = s.usage.reserve(ref.Namespace, reserve); err != nil {
			return nil, false, false, err
		}
	}
	before, _ := os.Stat(indexPath)
	// What is published must be what was received: PublishFile refuses a
	// staged file whose digest is no longer the one computed as it arrived.
	// That can only mean our own staging was corrupted, hence a plain error
	// (a 500, logged), not ErrInvalidPack.
	_, err = s.layout.PublishFile(ref, staged, digest, s.now())
	stored(err == nil)
	if err != nil {
		return nil, false, false, err
	}
	if damaged {
		// The stored tarball is now the published one (PublishFile only
		// succeeds for a damaged version by restoring it): serve it again.
		s.damaged.Delete(damagedKey)
		repaired = true
	}
	// Only a publish that changed what is stored touches the search
	// entries: an unchanged re-publish (which anyone with a token can
	// repeat at will) leaves the index file alone and costs nothing here.
	if after, err := os.Stat(indexPath); err != nil || before == nil ||
		!os.SameFile(before, after) || !before.ModTime().Equal(after.ModTime()) || before.Size() != after.Size() {
		existed = false
		s.summaries.refresh(s.layout, ref)
		if s.mirror != nil {
			s.mirror.localChanged(ref)
		}
	}
	manifestJSON, err = os.ReadFile(s.layout.VersionFile(ref, ref.Tag, "manifest.json"))
	return manifestJSON, existed, repaired, err
}

// fileSize is the size of the file at path, or 0 if it can't be read.
func fileSize(path string) int64 {
	fi, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return fi.Size()
}
