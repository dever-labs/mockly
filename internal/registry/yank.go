package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/dever-labs/mockly/internal/pack"
)

// Pack actions: yank, unyank, deprecate, undeprecate and remove. Their
// durable record is the layout's per-pack state file (pack.UpdateState),
// outside the served tree; the served index.json is made to agree with it.

// Action labels, for the audit log and mockly_registry_pack_actions_total.
const (
	actionYank        = "yank"
	actionUnyank      = "unyank"
	actionDeprecate   = "deprecate"
	actionUndeprecate = "undeprecate"
	actionRemove      = "remove"
)

// Outcome labels of mockly_registry_pack_actions_total.
const (
	outcomeChanged      = "changed"
	outcomeUnchanged    = "unchanged"
	outcomeUnauthorized = "unauthorized"
	outcomeForbidden    = "forbidden"
	outcomeNotFound     = "not_found"
	outcomeConflict     = "conflict"
	outcomeInvalid      = "invalid"
	outcomeError        = "error"
)

// maxActionBody caps the JSON body of a pack action.
const maxActionBody = 16 << 10

// actionRequest is the body of a pack action.
type actionRequest struct {
	Reason  string `json:"reason"`
	Message string `json:"message"`
}

// errActionConflict wraps the refusals that are 409s.
var errActionConflict = errors.New("conflict")

func (s *Server) handleYank(w http.ResponseWriter, r *http.Request) {
	s.packAction(w, r, actionYank)
}

func (s *Server) handleUnyank(w http.ResponseWriter, r *http.Request) {
	s.packAction(w, r, actionUnyank)
}

func (s *Server) handleDeprecate(w http.ResponseWriter, r *http.Request) {
	s.packAction(w, r, actionDeprecate)
}

func (s *Server) handleUndeprecate(w http.ResponseWriter, r *http.Request) {
	s.packAction(w, r, actionUndeprecate)
}

func (s *Server) handleRemove(w http.ResponseWriter, r *http.Request) {
	s.packAction(w, r, actionRemove)
}

// packAction authorises, validates and applies one action, answering the
// request, and counts and audits it.
func (s *Server) packAction(w http.ResponseWriter, r *http.Request, action string) {
	outcome := s.doPackAction(w, r, action)
	s.metrics.packActions.WithLabelValues(action, outcome).Inc()
}

func (s *Server) doPackAction(w http.ResponseWriter, r *http.Request, action string) string {
	t := s.requestToken(r)
	if t == nil {
		s.unauthorizedRequest(w, r, action+" requires a token")
		return outcomeUnauthorized
	}
	withTag := action == actionYank || action == actionUnyank || action == actionRemove
	ref, err := pathRef(r, withTag)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return outcomeInvalid
	}
	label := ref.Repository()
	if withTag {
		label += ":" + ref.Tag
	}
	switch {
	case action == actionRemove && !t.admin:
		writeError(w, http.StatusForbidden, fmt.Sprintf("token %q is not an admin token; removing a version takes one (admin: true)", t.name))
		return outcomeForbidden
	case !t.mayPublish(ref.Namespace):
		if s.cfg.Private && !t.mayRead(ref.Namespace) {
			writeError(w, http.StatusNotFound, "not found")
			return outcomeNotFound
		}
		writeError(w, http.StatusForbidden, fmt.Sprintf("token %q may not publish to namespace %q, so it may not %s its packs", t.name, ref.Namespace, action))
		return outcomeForbidden
	}
	var req actionRequest
	if r.ContentLength != 0 {
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxActionBody))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil && !errors.Is(err, io.EOF) {
			writeError(w, http.StatusBadRequest, "the body must be a JSON object: "+err.Error())
			return outcomeInvalid
		}
	}
	req.Reason, req.Message = strings.TrimSpace(req.Reason), strings.TrimSpace(req.Message)
	if msg := validActionText(action, req); msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return outcomeInvalid
	}
	if s.lock == nil {
		writeError(w, http.StatusServiceUnavailable, "the registry's storage is not writable; it is serving reads only")
		return outcomeError
	}
	origin, err := s.packOrigin(ref)
	if err != nil {
		s.internalError(w, "reading pack origin", err)
		return outcomeError
	}
	if origin == originUpstream {
		writeError(w, http.StatusConflict, fmt.Sprintf("%s is an upstream registry's pack (mirrored from it): %s it on the upstream, and this mirror follows within upstream.index_ttl", ref.Repository(), action))
		return outcomeConflict
	}

	changed, removedBytes := false, false
	unlock := s.packs.lock(ref.Repository())
	_, err = s.layout.UpdateState(ref.Namespace, ref.Name, func(ix *pack.Index, st *pack.PackState) error {
		var listed *pack.IndexVersion
		if withTag {
			if listed = ix.Find(ref.Tag); listed == nil {
				return pack.ErrNoSuchPack
			}
		}
		now := s.now().UTC()
		vs := st.Versions[ref.Tag]
		switch action {
		case actionYank:
			if vs != nil && vs.Removed {
				return nil // removed is yanked for good
			}
			if vs != nil && vs.Yanked && vs.Reason == req.Reason {
				return nil
			}
			st.Versions[ref.Tag] = &pack.VersionState{Yanked: true, Reason: req.Reason, At: now, By: t.name}
		case actionUnyank:
			switch {
			case vs != nil && vs.Removed:
				return fmt.Errorf("%w: %s was removed from the registry; a removed version can't be unyanked", errActionConflict, label)
			case vs == nil || !vs.Yanked:
				return nil
			}
			delete(st.Versions, ref.Tag)
		case actionDeprecate:
			if st.Deprecated != nil && st.Deprecated.Message == req.Message {
				return nil
			}
			st.Deprecated = &pack.Deprecation{Message: req.Message, At: now}
		case actionUndeprecate:
			if st.Deprecated == nil {
				return nil
			}
			st.Deprecated = nil
		case actionRemove:
			if vs != nil && vs.Removed {
				return nil
			}
			// The removal's reason replaces a yank's: it is what clients
			// asking for the version are told from now on.
			st.Versions[ref.Tag] = &pack.VersionState{
				Yanked: true, Reason: req.Reason, At: now, By: t.name,
				Removed: true, RemovedReason: req.Reason, RemovedAt: now,
				SHA256: listed.SHA256, PublishedAt: listed.PublishedAt,
			}
			removedBytes = true
		}
		changed = true
		return nil
	})
	if err == nil && changed {
		s.summaries.refresh(s.layout, ref)
		if s.mirror != nil {
			s.mirror.localChanged(ref)
		}
		if removedBytes {
			s.damaged.Delete(ref.Repository() + ":" + ref.Tag)
		}
	}
	unlock()
	switch {
	case err == nil:
	case errors.Is(err, pack.ErrNoSuchPack):
		writeError(w, http.StatusNotFound, "no such "+map[bool]string{true: "version", false: "pack"}[withTag])
		return outcomeNotFound
	case errors.Is(err, errActionConflict):
		writeError(w, http.StatusConflict, strings.TrimPrefix(err.Error(), errActionConflict.Error()+": "))
		return outcomeConflict
	case errors.Is(err, pack.ErrInvalidPack):
		writeError(w, http.StatusBadRequest, err.Error())
		return outcomeInvalid
	default:
		s.internalError(w, action, err)
		return outcomeError
	}
	if removedBytes {
		if err := s.usage.load(s.cfg.Storage); err != nil {
			s.log.Warn("measuring stored packs after a removal", "err", err)
		}
		s.probe.expire()
	}

	reason := req.Reason
	if action == actionDeprecate {
		reason = req.Message
	}
	outcome := outcomeUnchanged
	if changed {
		outcome = outcomeChanged
		// One line per change, for whoever has to answer "who yanked this?".
		s.log.Info("audit", "action", action, "pack", ref.Repository(), "tag", ref.Tag, "token", t.name, "reason", reason)
	}
	writeJSON(w, http.StatusOK, pack.PackAction{Pack: ref.Repository(), Tag: ref.Tag, Action: action, Changed: changed, Reason: req.Reason, Message: req.Message})
	return outcome
}

// validActionText checks an action's reason or message, returning why it
// is refused ("" if it isn't).
func validActionText(action string, req actionRequest) string {
	text, what, limit := req.Reason, "reason", pack.MaxYankReasonBytes
	if action == actionDeprecate || action == actionUndeprecate {
		text, what, limit = req.Message, "message", pack.MaxDeprecationMessageBytes
	}
	switch {
	case action == actionRemove && text == "":
		return "removing a version needs a reason (it is what clients that still ask for it are told)"
	case len(text) > limit:
		return fmt.Sprintf("the %s is %d bytes, over the %d-byte limit", what, len(text), limit)
	case !utf8.ValidString(text) || strings.ContainsAny(text, "\r\n\x00"):
		return fmt.Sprintf("the %s must be one line of UTF-8 text", what)
	}
	return ""
}

// removedVersion reports whether ref's version was removed — locally, or
// on the upstream of a mirrored pack — and why.
func (s *Server) removedVersion(r *http.Request, ref pack.Reference) (reason string, removed bool) {
	if ix, err := s.layout.ReadIndex(ref.Namespace, ref.Name); err == nil {
		if v := ix.Find(ref.Tag); v != nil && v.Removed {
			return v.YankedReason, true
		}
	}
	if s.mirror == nil {
		return "", false
	}
	if consults, err := s.mirror.consults(ref); err != nil || !consults {
		return "", false
	}
	e, err := s.mirror.index(r.Context(), ref, s.mirror.ttl)
	if err != nil || e.ix == nil {
		return "", false
	}
	if v := e.ix.Find(ref.Tag); v != nil && v.Removed {
		return v.YankedReason, true
	}
	return "", false
}

// gone answers a request for a removed version's file.
func gone(w http.ResponseWriter, ref pack.Reference, reason string) {
	msg := fmt.Sprintf("%s:%s was removed from the registry", ref.Repository(), ref.Tag)
	if reason != "" {
		msg += ": " + reason
	}
	writeError(w, http.StatusGone, msg)
}

// withTag is ref with another tag.
func withTag(ref pack.Reference, tag string) pack.Reference {
	ref.Tag = tag
	return ref
}
