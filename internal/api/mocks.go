package api

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/dever-labs/mockly/internal/config"
)

// This file holds the one implementation of the mock endpoints
// (GET/POST /api/mocks/<protocol>, PUT/PATCH/DELETE /api/mocks/<protocol>/{id},
// GET/POST /api/snmp/traps) for every protocol, and the rules they share
// about mock packs:
//
//   - An entry that comes from a pack (Source != "") is read-only: it is
//     listed, with its source, but cannot be updated, patched, replaced or
//     deleted, and no entry can be created under its id. Such a request is
//     answered 409 Conflict. A pack is third-party content merged at
//     startup; what it serves is changed in the pack, or overridden in the
//     local config.
//   - A client can never choose an entry's source, nor the path prefix a
//     pack was mounted under (request.path_prefix for HTTP, path_prefix for
//     CoAP): both are set by the pack merge only, and a request body that
//     sets either is answered 400 Bad Request. So nothing created or changed
//     through the API can pass for a pack's entry, become read-only, or move
//     to another part of the URL space.
//   - The list keeps its documented order: the local entries, in order, then
//     the packs' entries.

// mockList is one protocol's list of mocks (or SMTP rules, IMAP mailboxes,
// FTP files, SNMP traps) as the endpoints above see it.
type mockList[T any] struct {
	protocol string // "http": as in the "http protocol not enabled" error
	noun     string // "mock", "rule", "mailbox", "file", "trap": for messages
	missing  string // the 404 message; "<noun> not found" when empty
	idPrefix string // generated ids are "<idPrefix>-<nanoseconds>"

	// get and set read and replace the list; both are nil when the protocol
	// is not enabled.
	get func() []T
	set func([]T)

	// ref returns the entry's id and source fields.
	ref func(*T) (id, source *string)

	// upsert makes a POST with the id of an existing local entry replace it
	// instead of adding a second entry with that id.
	upsert bool
	// check validates an entry received from a client, beyond the rules
	// every protocol shares (optional).
	check func(*T) error
	// defaults fills in what a created entry may leave out (optional).
	defaults func(*T)
	// effectivePath is set for the protocols whose entries are served under
	// a path (HTTP, CoAP): it returns where the entry answers, see
	// config.HTTPRequest.DisplayPath. Responses carry it as the read-only
	// "effective_path".
	effectivePath func(*T) string
}

func (l *mockList[T]) enabled() bool { return l.get != nil }

func (l *mockList[T]) notEnabled(w http.ResponseWriter) {
	writeError(w, http.StatusServiceUnavailable, l.protocol+" protocol not enabled")
}

func (l *mockList[T]) notFound(w http.ResponseWriter) {
	msg := l.missing
	if msg == "" {
		msg = l.noun + " not found"
	}
	writeError(w, http.StatusNotFound, msg)
}

func (l *mockList[T]) idOf(m *T) string {
	id, _ := l.ref(m)
	return *id
}

func (l *mockList[T]) sourceOf(m *T) string {
	_, source := l.ref(m)
	return *source
}

// find looks an id up in the list: the index of the first local entry with
// that id (-1 if none), and the pack of the first pack entry with it (""
// if none).
func (l *mockList[T]) find(items []T, id string) (local int, pack string) {
	local = -1
	for i := range items {
		if l.idOf(&items[i]) != id {
			continue
		}
		switch src := l.sourceOf(&items[i]); {
		case src == "" && local < 0:
			local = i
		case src != "" && pack == "":
			pack = src
		}
	}
	return local, pack
}

// ordered returns a new list with the local entries of items, in order,
// followed by the packs' entries, in order. Every write goes through it, so
// the list never aliases the one a protocol server (or the loaded config)
// handed out, and an entry added through the API lands with the local
// entries, ahead of every pack's.
func (l *mockList[T]) ordered(items []T) []T {
	out := make([]T, 0, len(items))
	for i := range items {
		if l.sourceOf(&items[i]) == "" {
			out = append(out, items[i])
		}
	}
	for i := range items {
		if l.sourceOf(&items[i]) != "" {
			out = append(out, items[i])
		}
	}
	return out
}

// readOnlyMessage is the error for an attempt to change a pack's entry.
func readOnlyMessage(noun, id, pack string) string {
	return fmt.Sprintf("%s %q comes from pack %s and is read-only; change it in the pack or override it by defining a %s with the same id in your config", noun, id, pack, noun)
}

// writeReadOnly answers 409 Conflict for an attempt to change a pack's entry.
func writeReadOnly(w http.ResponseWriter, noun, id, pack string) {
	writeJSON(w, http.StatusConflict, map[string]string{
		"error": readOnlyMessage(noun, id, pack),
		"pack":  pack,
	})
}

const (
	sourceNotSettable     = `"source" cannot be set through the API: it names the pack an entry was loaded from and is set by Mockly only; leave it out`
	pathPrefixNotSettable = `%s cannot be set through the API: it is the path_prefix a pack is mounted under, applied when packs are merged at startup (set path_prefix on the pack's packs: entry in your config instead); put the full path in "path"`
)

// mockView is how an entry of a protocol with paths is written in a
// response: the entry, plus where it effectively answers.
type mockView[T any] struct {
	Mock          T
	EffectivePath string
}

// MarshalJSON writes the entry's own JSON object with "effective_path"
// added to it.
func (v mockView[T]) MarshalJSON() ([]byte, error) {
	raw, err := json.Marshal(v.Mock)
	if err != nil {
		return nil, err
	}
	path, err := json.Marshal(v.EffectivePath)
	if err != nil {
		return nil, err
	}
	raw = bytes.TrimSuffix(bytes.TrimSpace(raw), []byte("}"))
	if !bytes.Equal(raw, []byte("{")) {
		raw = append(raw, ',')
	}
	raw = append(raw, `"effective_path":`...)
	raw = append(raw, path...)
	return append(raw, '}'), nil
}

// view is the response form of one entry.
func (l *mockList[T]) view(m T) interface{} {
	if l.effectivePath == nil {
		return m
	}
	return mockView[T]{Mock: m, EffectivePath: l.effectivePath(&m)}
}

// views is the response form of the whole list.
func (l *mockList[T]) views(items []T) interface{} {
	if l.effectivePath == nil || items == nil {
		return items
	}
	out := make([]interface{}, len(items))
	for i := range items {
		out[i] = l.view(items[i])
	}
	return out
}

// readOnlyInput is what a request body may carry that no client can set.
type readOnlyInput struct {
	Source        *string `json:"source"`
	EffectivePath *string `json:"effective_path"`
}

// readJSONBody reads a JSON request body, with decodeBody's content-type
// rule.
func readJSONBody(r *http.Request) ([]byte, error) {
	ct := r.Header.Get("Content-Type")
	if !strings.Contains(ct, "application/json") && ct != "" {
		return nil, fmt.Errorf("unsupported content-type: %s", ct)
	}
	return io.ReadAll(r.Body)
}

// decodeJSON decodes the first JSON value of data, as decodeBody does for a
// request body.
func decodeJSON(data []byte, v interface{}) error {
	return json.NewDecoder(bytes.NewReader(data)).Decode(v)
}

// decode reads an entry from a request body.
func (l *mockList[T]) decode(r *http.Request) (T, readOnlyInput, error) {
	var m T
	var ro readOnlyInput
	data, err := readJSONBody(r)
	if err != nil {
		return m, ro, err
	}
	if err := decodeJSON(data, &m); err != nil {
		return m, ro, err
	}
	// What the body says about the read-only fields that are not part of
	// the entry itself is read separately.
	err = decodeJSON(data, &ro)
	return m, ro, err
}

// validate applies the rules on an entry received from a client.
func (l *mockList[T]) validate(m *T, ro readOnlyInput) error {
	if l.sourceOf(m) != "" {
		return errors.New(sourceNotSettable)
	}
	if l.check != nil {
		if err := l.check(m); err != nil {
			return err
		}
	}
	// "effective_path" is derived, never stored. A client that sends back
	// what it got from a GET (the common "read, change one field, PUT" loop)
	// is tolerated as long as the value still says where the entry it sends
	// would answer; anything else would be a path the client believes it set
	// and did not, so it is refused rather than silently dropped.
	if l.effectivePath != nil && ro.EffectivePath != nil {
		if want := l.effectivePath(m); *ro.EffectivePath != want {
			return fmt.Errorf(`"effective_path" is read-only (it is computed from the path fields, and would be %q for this %s, not %q); leave it out and set "path" or "path_regex"`, want, l.noun, *ro.EffectivePath)
		}
	}
	return nil
}

// listMocks answers GET /api/mocks/<protocol>.
func listMocks[T any](w http.ResponseWriter, l mockList[T]) {
	if !l.enabled() {
		writeJSON(w, http.StatusOK, []T{})
		return
	}
	writeJSON(w, http.StatusOK, l.views(l.get()))
}

// addMock answers POST /api/mocks/<protocol>.
func addMock[T any](w http.ResponseWriter, r *http.Request, l mockList[T]) {
	if !l.enabled() {
		l.notEnabled(w)
		return
	}
	m, ro, err := l.decode(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := l.validate(&m, ro); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	id, _ := l.ref(&m)
	if *id == "" {
		*id = fmt.Sprintf("%s-%d", l.idPrefix, time.Now().UnixNano())
	}
	if l.defaults != nil {
		l.defaults(&m)
	}
	items := l.ordered(l.get())
	local, pack := l.find(items, *id)
	switch {
	case local >= 0 && l.upsert:
		items[local] = m
	case local < 0 && pack != "":
		// The id is a pack entry's: a second entry under it would shadow
		// the pack's in every by-id operation, which is how a pack entry
		// is replaced without saying so.
		writeReadOnly(w, l.noun, *id, pack)
		return
	default:
		items = l.ordered(append(items, m))
	}
	l.set(items)
	writeJSON(w, http.StatusCreated, l.view(m))
}

// updateMock answers PUT /api/mocks/<protocol>/{id}.
func updateMock[T any](w http.ResponseWriter, r *http.Request, l mockList[T]) {
	if !l.enabled() {
		l.notEnabled(w)
		return
	}
	id := chi.URLParam(r, "id")
	updated, ro, err := l.decode(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	items := l.ordered(l.get())
	local, pack := l.find(items, id)
	if local < 0 {
		if pack != "" {
			writeReadOnly(w, l.noun, id, pack)
			return
		}
		l.notFound(w)
		return
	}
	if err := l.validate(&updated, ro); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	uid, _ := l.ref(&updated)
	*uid = id
	items[local] = updated
	l.set(items)
	writeJSON(w, http.StatusOK, l.view(updated))
}

// patchMock answers PATCH /api/mocks/<protocol>/{id}: apply changes the
// fields of the entry that the patch names.
func patchMock[T, P any](w http.ResponseWriter, r *http.Request, l mockList[T], apply func(*T, P)) {
	if !l.enabled() {
		l.notEnabled(w)
		return
	}
	id := chi.URLParam(r, "id")
	var patch P
	var ro readOnlyInput
	data, err := readJSONBody(r)
	if err == nil {
		err = decodeJSON(data, &patch)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := decodeJSON(data, &ro); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	items := l.ordered(l.get())
	local, pack := l.find(items, id)
	if local < 0 {
		if pack != "" {
			writeReadOnly(w, l.noun, id, pack)
			return
		}
		l.notFound(w)
		return
	}
	if ro.Source != nil && *ro.Source != "" {
		writeError(w, http.StatusBadRequest, sourceNotSettable)
		return
	}
	apply(&items[local], patch)
	l.set(items)
	writeJSON(w, http.StatusOK, l.view(items[local]))
}

// deleteMock answers DELETE /api/mocks/<protocol>/{id}: it removes the local
// entries with that id.
func deleteMock[T any](w http.ResponseWriter, r *http.Request, l mockList[T]) {
	if !l.enabled() {
		l.notEnabled(w)
		return
	}
	id := chi.URLParam(r, "id")
	items := l.ordered(l.get())
	local, pack := l.find(items, id)
	if local < 0 {
		if pack != "" {
			writeReadOnly(w, l.noun, id, pack)
			return
		}
		l.notFound(w)
		return
	}
	kept := make([]T, 0, len(items))
	for i := range items {
		if l.idOf(&items[i]) == id && l.sourceOf(&items[i]) == "" {
			continue
		}
		kept = append(kept, items[i])
	}
	l.set(kept)
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}

// addSources records the pack of every pack entry of the list in set.
func addSources[T any](set map[string]bool, l mockList[T]) {
	if !l.enabled() {
		return
	}
	items := l.get()
	for i := range items {
		if src := l.sourceOf(&items[i]); src != "" {
			set[src] = true
		}
	}
}

// knownPacks lists the packs this instance knows: every pack that some
// loaded mock or scenario comes from, and every pack namespace of the state
// store. Sorted.
func (s *Server) knownPacks() []string {
	set := map[string]bool{}
	addSources(set, s.httpMocks())
	addSources(set, s.wsMocks())
	addSources(set, s.grpcMocks())
	addSources(set, s.graphqlMocks())
	addSources(set, s.tcpMocks())
	addSources(set, s.redisMocks())
	addSources(set, s.smtpRules())
	addSources(set, s.mqttMocks())
	addSources(set, s.natsMocks())
	addSources(set, s.snmpMocks())
	addSources(set, s.snmpTraps())
	addSources(set, s.dnsMocks())
	addSources(set, s.amqpMocks())
	addSources(set, s.kafkaMocks())
	addSources(set, s.ldapMocks())
	addSources(set, s.imapMailboxes())
	addSources(set, s.ftpFiles())
	addSources(set, s.memcachedMocks())
	addSources(set, s.stompMocks())
	addSources(set, s.coapMocks())
	addSources(set, s.sipMocks())
	if s.scenarios != nil {
		for _, sc := range s.scenarios.All() {
			if sc.Source != "" {
				set[sc.Source] = true
			}
		}
	}
	if s.store != nil {
		for _, ns := range s.store.Namespaces() {
			set[ns] = true
		}
	}
	// A pack whose servers all run on ports of its own (port_offset): its
	// calls are in the shared request log.
	if cfg := s.currentConfig(); cfg != nil {
		for _, own := range cfg.PackServers {
			set[own.Source] = true
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

// packParam reads the optional "?pack=<host/namespace/name>" query
// parameter, which addresses a pack's state, scenario or call counter
// instead of the local config's. It answers 404 and returns ok=false when
// the parameter names a pack this instance does not know.
func (s *Server) packParam(w http.ResponseWriter, r *http.Request) (pack string, ok bool) {
	pack = r.URL.Query().Get("pack")
	if pack == "" {
		return "", true
	}
	known := s.knownPacks()
	for _, p := range known {
		if p == pack {
			return pack, true
		}
	}
	msg := fmt.Sprintf("no pack %q is loaded", pack)
	if len(known) > 0 {
		msg += " (?pack= takes a pack's host/namespace/name, without a version; loaded: " + strings.Join(known, ", ") + ")"
	} else {
		msg += " (no packs are loaded)"
	}
	writeError(w, http.StatusNotFound, msg)
	return "", false
}

// ---------------------------------------------------------------------------
// The lists, one per protocol
// ---------------------------------------------------------------------------

func (s *Server) httpMocks() mockList[config.HTTPMock] {
	l := mockList[config.HTTPMock]{
		protocol: "http", noun: "mock", idPrefix: "http",
		ref: func(m *config.HTTPMock) (*string, *string) { return &m.ID, &m.Source },
		// Upsert by ID rather than always appending: re-running "mockly add
		// page --file/--dir" (a natural part of iterating on a page's
		// content or re-applying the same scaffold after a restart)
		// deterministically reuses the same generated ID(s), so a second
		// run should replace the existing mock, not silently duplicate it
		// (which would otherwise leave two same-ID mocks registered, only
		// one of which is reachable via the update/delete-by-ID endpoints).
		upsert: true,
		check: func(m *config.HTTPMock) error {
			if m.Request.PathPrefix != "" {
				return fmt.Errorf(pathPrefixNotSettable, `"request.path_prefix"`)
			}
			return resolveAddedMockBody(m)
		},
		effectivePath: func(m *config.HTTPMock) string { return m.Request.DisplayPath() },
	}
	if s.http != nil {
		l.get, l.set = s.http.GetMocks, s.http.SetMocks
	}
	return l
}

func (s *Server) wsMocks() mockList[config.WebSocketMock] {
	l := mockList[config.WebSocketMock]{
		protocol: "websocket", noun: "mock", idPrefix: "ws",
		ref: func(m *config.WebSocketMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.ws != nil {
		l.get, l.set = s.ws.GetMocks, s.ws.SetMocks
	}
	return l
}

func (s *Server) grpcMocks() mockList[config.GRPCMock] {
	l := mockList[config.GRPCMock]{
		protocol: "grpc", noun: "mock", idPrefix: "grpc",
		ref: func(m *config.GRPCMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.grpc != nil {
		l.get, l.set = s.grpc.GetMocks, s.grpc.SetMocks
	}
	return l
}

func (s *Server) graphqlMocks() mockList[config.GraphQLMock] {
	l := mockList[config.GraphQLMock]{
		protocol: "graphql", noun: "mock", idPrefix: "gql",
		ref: func(m *config.GraphQLMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.graphql != nil {
		l.get, l.set = s.graphql.GetMocks, s.graphql.SetMocks
	}
	return l
}

func (s *Server) tcpMocks() mockList[config.TCPMock] {
	l := mockList[config.TCPMock]{
		protocol: "tcp", noun: "mock", idPrefix: "tcp",
		ref: func(m *config.TCPMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.tcp != nil {
		l.get, l.set = s.tcp.GetMocks, s.tcp.SetMocks
	}
	return l
}

func (s *Server) redisMocks() mockList[config.RedisMock] {
	l := mockList[config.RedisMock]{
		protocol: "redis", noun: "mock", idPrefix: "redis",
		ref: func(m *config.RedisMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.redis != nil {
		l.get, l.set = s.redis.GetMocks, s.redis.SetMocks
	}
	return l
}

func (s *Server) smtpRules() mockList[config.SMTPRule] {
	l := mockList[config.SMTPRule]{
		protocol: "smtp", noun: "rule", idPrefix: "smtp",
		ref: func(m *config.SMTPRule) (*string, *string) { return &m.ID, &m.Source },
		defaults: func(m *config.SMTPRule) {
			if m.Action == "" {
				m.Action = "accept"
			}
		},
	}
	if s.smtp != nil {
		l.get, l.set = s.smtp.GetRules, s.smtp.SetRules
	}
	return l
}

func (s *Server) mqttMocks() mockList[config.MQTTMock] {
	l := mockList[config.MQTTMock]{
		protocol: "mqtt", noun: "mock", idPrefix: "mqtt",
		ref: func(m *config.MQTTMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.mqtt != nil {
		l.get, l.set = s.mqtt.GetMocks, s.mqtt.SetMocks
	}
	return l
}

func (s *Server) natsMocks() mockList[config.NATSMock] {
	l := mockList[config.NATSMock]{
		protocol: "nats", noun: "mock", idPrefix: "nats",
		ref: func(m *config.NATSMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.nats != nil {
		l.get, l.set = s.nats.GetMocks, s.nats.SetMocks
	}
	return l
}

func (s *Server) snmpMocks() mockList[config.SNMPMock] {
	l := mockList[config.SNMPMock]{
		protocol: "snmp", noun: "mock", idPrefix: "snmp",
		ref: func(m *config.SNMPMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.snmp != nil {
		l.get, l.set = s.snmp.GetMocks, s.snmp.SetMocks
	}
	return l
}

func (s *Server) snmpTraps() mockList[config.SNMPTrap] {
	l := mockList[config.SNMPTrap]{
		protocol: "snmp", noun: "trap", idPrefix: "trap",
		ref: func(m *config.SNMPTrap) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.snmp != nil {
		l.get, l.set = s.snmp.GetTraps, s.snmp.SetTraps
	}
	return l
}

func (s *Server) dnsMocks() mockList[config.DNSMock] {
	l := mockList[config.DNSMock]{
		protocol: "dns", noun: "mock", idPrefix: "dns",
		ref: func(m *config.DNSMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.dns != nil {
		l.get, l.set = s.dns.GetMocks, s.dns.SetMocks
	}
	return l
}

func (s *Server) amqpMocks() mockList[config.AMQPMock] {
	l := mockList[config.AMQPMock]{
		protocol: "amqp", noun: "mock", idPrefix: "amqp",
		ref: func(m *config.AMQPMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.amqp != nil {
		l.get, l.set = s.amqp.GetMocks, s.amqp.SetMocks
	}
	return l
}

func (s *Server) kafkaMocks() mockList[config.KafkaMock] {
	l := mockList[config.KafkaMock]{
		protocol: "kafka", noun: "mock", idPrefix: "kafka",
		ref: func(m *config.KafkaMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.kafka != nil {
		l.get, l.set = s.kafka.GetMocks, s.kafka.SetMocks
	}
	return l
}

func (s *Server) ldapMocks() mockList[config.LDAPMock] {
	l := mockList[config.LDAPMock]{
		protocol: "ldap", noun: "mock", idPrefix: "ldap",
		ref: func(m *config.LDAPMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.ldap != nil {
		l.get, l.set = s.ldap.GetMocks, s.ldap.SetMocks
	}
	return l
}

// The IMAP and FTP endpoints have always answered "mock not found" for an
// unknown mailbox or file.
func (s *Server) imapMailboxes() mockList[config.IMAPMailbox] {
	l := mockList[config.IMAPMailbox]{
		protocol: "imap", noun: "mailbox", missing: "mock not found", idPrefix: "imap",
		ref: func(m *config.IMAPMailbox) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.imap != nil {
		l.get, l.set = s.imap.GetMailboxes, s.imap.SetMailboxes
	}
	return l
}

func (s *Server) ftpFiles() mockList[config.FTPFile] {
	l := mockList[config.FTPFile]{
		protocol: "ftp", noun: "file", missing: "mock not found", idPrefix: "ftp",
		ref: func(m *config.FTPFile) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.ftp != nil {
		l.get, l.set = s.ftp.GetFiles, s.ftp.SetFiles
	}
	return l
}

func (s *Server) memcachedMocks() mockList[config.MemcachedMock] {
	l := mockList[config.MemcachedMock]{
		protocol: "memcached", noun: "mock", idPrefix: "memcached",
		ref: func(m *config.MemcachedMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.memcached != nil {
		l.get, l.set = s.memcached.GetMocks, s.memcached.SetMocks
	}
	return l
}

func (s *Server) stompMocks() mockList[config.STOMPMock] {
	l := mockList[config.STOMPMock]{
		protocol: "stomp", noun: "mock", idPrefix: "stomp",
		ref: func(m *config.STOMPMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.stomp != nil {
		l.get, l.set = s.stomp.GetMocks, s.stomp.SetMocks
	}
	return l
}

func (s *Server) coapMocks() mockList[config.CoAPMock] {
	l := mockList[config.CoAPMock]{
		protocol: "coap", noun: "mock", idPrefix: "coap",
		ref: func(m *config.CoAPMock) (*string, *string) { return &m.ID, &m.Source },
		check: func(m *config.CoAPMock) error {
			if m.PathPrefix != "" {
				return fmt.Errorf(pathPrefixNotSettable, `"path_prefix"`)
			}
			return nil
		},
		effectivePath: func(m *config.CoAPMock) string { return m.DisplayPath() },
	}
	if s.coap != nil {
		l.get, l.set = s.coap.GetMocks, s.coap.SetMocks
	}
	return l
}

func (s *Server) sipMocks() mockList[config.SIPMock] {
	l := mockList[config.SIPMock]{
		protocol: "sip", noun: "mock", idPrefix: "sip",
		ref: func(m *config.SIPMock) (*string, *string) { return &m.ID, &m.Source },
	}
	if s.sip != nil {
		l.get, l.set = s.sip.GetMocks, s.sip.SetMocks
	}
	return l
}

// ---------------------------------------------------------------------------
// The handlers
// ---------------------------------------------------------------------------

func (s *Server) listHTTPMocks(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.httpMocks()) }
func (s *Server) addHTTPMock(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.httpMocks()) }
func (s *Server) updateHTTPMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.httpMocks())
}
func (s *Server) deleteHTTPMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.httpMocks())
}

func (s *Server) patchHTTPMock(w http.ResponseWriter, r *http.Request) {
	patchMock(w, r, s.httpMocks(), func(m *config.HTTPMock, patch httpResponsePatch) {
		if patch.Status != nil {
			m.Response.Status = *patch.Status
		}
		if patch.Body != nil {
			m.Response.Body = config.NewHTTPBodyLiteral(*patch.Body)
		}
		if patch.Headers != nil {
			// A fresh map: the entry's own is shared with the list the
			// protocol server (and the loaded config) holds.
			headers := make(map[string]string, len(m.Response.Headers)+len(patch.Headers))
			for k, v := range m.Response.Headers {
				headers[k] = v
			}
			for k, v := range patch.Headers {
				headers[k] = v
			}
			m.Response.Headers = headers
		}
		if patch.Delay != nil {
			m.Response.Delay = *patch.Delay
		}
	})
}

func (s *Server) listWSMocks(w http.ResponseWriter, _ *http.Request)  { listMocks(w, s.wsMocks()) }
func (s *Server) addWSMock(w http.ResponseWriter, r *http.Request)    { addMock(w, r, s.wsMocks()) }
func (s *Server) updateWSMock(w http.ResponseWriter, r *http.Request) { updateMock(w, r, s.wsMocks()) }
func (s *Server) deleteWSMock(w http.ResponseWriter, r *http.Request) { deleteMock(w, r, s.wsMocks()) }

func (s *Server) patchWSMock(w http.ResponseWriter, r *http.Request) {
	patchMock(w, r, s.wsMocks(), func(m *config.WebSocketMock, patch wsOnConnectPatch) {
		// A copy: the entry's own action is shared with the list the
		// protocol server (and the loaded config) holds.
		action := config.WebSocketAction{}
		if m.OnConnect != nil {
			action = *m.OnConnect
		}
		if patch.Send != nil {
			action.Send = *patch.Send
		}
		if patch.Delay != nil {
			action.Delay = *patch.Delay
		}
		m.OnConnect = &action
	})
}

func (s *Server) listGRPCMocks(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.grpcMocks()) }
func (s *Server) addGRPCMock(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.grpcMocks()) }
func (s *Server) updateGRPCMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.grpcMocks())
}
func (s *Server) deleteGRPCMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.grpcMocks())
}

func (s *Server) patchGRPCMock(w http.ResponseWriter, r *http.Request) {
	patchMock(w, r, s.grpcMocks(), func(m *config.GRPCMock, patch grpcResponsePatch) {
		if patch.Response != nil {
			m.Response = patch.Response
		}
		if patch.Error != nil {
			m.Error = patch.Error
		}
		if patch.Delay != nil {
			m.Delay = *patch.Delay
		}
	})
}

func (s *Server) listGraphQLMocks(w http.ResponseWriter, _ *http.Request) {
	listMocks(w, s.graphqlMocks())
}
func (s *Server) addGraphQLMock(w http.ResponseWriter, r *http.Request) {
	addMock(w, r, s.graphqlMocks())
}
func (s *Server) updateGraphQLMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.graphqlMocks())
}
func (s *Server) deleteGraphQLMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.graphqlMocks())
}

func (s *Server) listTCPMocks(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.tcpMocks()) }
func (s *Server) addTCPMock(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.tcpMocks()) }
func (s *Server) updateTCPMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.tcpMocks())
}
func (s *Server) deleteTCPMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.tcpMocks())
}

func (s *Server) listRedisMocks(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.redisMocks()) }
func (s *Server) addRedisMock(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.redisMocks()) }
func (s *Server) updateRedisMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.redisMocks())
}
func (s *Server) deleteRedisMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.redisMocks())
}

func (s *Server) listSMTPRules(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.smtpRules()) }
func (s *Server) addSMTPRule(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.smtpRules()) }
func (s *Server) updateSMTPRule(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.smtpRules())
}
func (s *Server) deleteSMTPRule(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.smtpRules())
}

func (s *Server) listMQTTMocks(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.mqttMocks()) }
func (s *Server) addMQTTMock(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.mqttMocks()) }
func (s *Server) updateMQTTMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.mqttMocks())
}
func (s *Server) deleteMQTTMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.mqttMocks())
}

func (s *Server) listNATSMocks(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.natsMocks()) }
func (s *Server) addNATSMock(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.natsMocks()) }
func (s *Server) updateNATSMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.natsMocks())
}
func (s *Server) deleteNATSMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.natsMocks())
}

func (s *Server) listSNMPMocks(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.snmpMocks()) }
func (s *Server) addSNMPMock(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.snmpMocks()) }
func (s *Server) updateSNMPMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.snmpMocks())
}
func (s *Server) deleteSNMPMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.snmpMocks())
}
func (s *Server) listSNMPTraps(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.snmpTraps()) }
func (s *Server) addSNMPTrap(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.snmpTraps()) }

func (s *Server) listDNSMocks(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.dnsMocks()) }
func (s *Server) addDNSMock(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.dnsMocks()) }
func (s *Server) updateDNSMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.dnsMocks())
}
func (s *Server) deleteDNSMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.dnsMocks())
}

func (s *Server) listAMQPMocks(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.amqpMocks()) }
func (s *Server) addAMQPMock(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.amqpMocks()) }
func (s *Server) updateAMQPMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.amqpMocks())
}
func (s *Server) deleteAMQPMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.amqpMocks())
}

func (s *Server) listKafkaMocks(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.kafkaMocks()) }
func (s *Server) addKafkaMock(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.kafkaMocks()) }
func (s *Server) updateKafkaMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.kafkaMocks())
}
func (s *Server) deleteKafkaMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.kafkaMocks())
}

func (s *Server) listLDAPMocks(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.ldapMocks()) }
func (s *Server) addLDAPMock(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.ldapMocks()) }
func (s *Server) updateLDAPMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.ldapMocks())
}
func (s *Server) deleteLDAPMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.ldapMocks())
}

func (s *Server) listIMAPMailboxes(w http.ResponseWriter, _ *http.Request) {
	listMocks(w, s.imapMailboxes())
}
func (s *Server) addIMAPMailbox(w http.ResponseWriter, r *http.Request) {
	addMock(w, r, s.imapMailboxes())
}
func (s *Server) updateIMAPMailbox(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.imapMailboxes())
}
func (s *Server) deleteIMAPMailbox(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.imapMailboxes())
}

func (s *Server) listFTPFiles(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.ftpFiles()) }
func (s *Server) addFTPFile(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.ftpFiles()) }
func (s *Server) updateFTPFile(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.ftpFiles())
}
func (s *Server) deleteFTPFile(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.ftpFiles())
}

func (s *Server) listMemcachedMocks(w http.ResponseWriter, _ *http.Request) {
	listMocks(w, s.memcachedMocks())
}
func (s *Server) addMemcachedMock(w http.ResponseWriter, r *http.Request) {
	addMock(w, r, s.memcachedMocks())
}
func (s *Server) updateMemcachedMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.memcachedMocks())
}
func (s *Server) deleteMemcachedMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.memcachedMocks())
}

func (s *Server) listSTOMPMocks(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.stompMocks()) }
func (s *Server) addSTOMPMock(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.stompMocks()) }
func (s *Server) updateSTOMPMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.stompMocks())
}
func (s *Server) deleteSTOMPMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.stompMocks())
}

func (s *Server) listCoAPMocks(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.coapMocks()) }
func (s *Server) addCoAPMock(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.coapMocks()) }
func (s *Server) updateCoAPMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.coapMocks())
}
func (s *Server) deleteCoAPMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.coapMocks())
}

func (s *Server) listSIPMocks(w http.ResponseWriter, _ *http.Request) { listMocks(w, s.sipMocks()) }
func (s *Server) addSIPMock(w http.ResponseWriter, r *http.Request)   { addMock(w, r, s.sipMocks()) }
func (s *Server) updateSIPMock(w http.ResponseWriter, r *http.Request) {
	updateMock(w, r, s.sipMocks())
}
func (s *Server) deleteSIPMock(w http.ResponseWriter, r *http.Request) {
	deleteMock(w, r, s.sipMocks())
}
