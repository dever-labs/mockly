package api

import (
	"net/http"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/protocols/amqpserver"
	"github.com/dever-labs/mockly/internal/protocols/kafkaserver"
	"github.com/dever-labs/mockly/internal/protocols/stompserver"
)

type DNSProtocol interface {
	ProtocolServer
	GetMocks() []config.DNSMock
	SetMocks([]config.DNSMock)
}

type AMQPProtocol interface {
	ProtocolServer
	GetMocks() []config.AMQPMock
	SetMocks([]config.AMQPMock)
	GetMessageStore() *amqpserver.MessageStore
}

type KafkaProtocol interface {
	ProtocolServer
	GetMocks() []config.KafkaMock
	SetMocks([]config.KafkaMock)
	GetMessageStore() *kafkaserver.MessageStore
}

type LDAPProtocol interface {
	ProtocolServer
	GetMocks() []config.LDAPMock
	SetMocks([]config.LDAPMock)
}

type IMAPProtocol interface {
	ProtocolServer
	GetMailboxes() []config.IMAPMailbox
	SetMailboxes([]config.IMAPMailbox)
}

type FTPProtocol interface {
	ProtocolServer
	GetFiles() []config.FTPFile
	SetFiles([]config.FTPFile)
}

type MemcachedProtocol interface {
	ProtocolServer
	GetMocks() []config.MemcachedMock
	SetMocks([]config.MemcachedMock)
}

type STOMPProtocol interface {
	ProtocolServer
	GetMocks() []config.STOMPMock
	SetMocks([]config.STOMPMock)
	GetMessageStore() *stompserver.MessageStore
}

type CoAPProtocol interface {
	ProtocolServer
	GetMocks() []config.CoAPMock
	SetMocks([]config.CoAPMock)
}

type SIPProtocol interface {
	ProtocolServer
	GetMocks() []config.SIPMock
	SetMocks([]config.SIPMock)
}

func (s *Server) listAMQPMessages(w http.ResponseWriter, r *http.Request) {
	if s.amqp == nil {
		writeJSON(w, http.StatusOK, []config.ReceivedAMQPMessage{})
		return
	}
	writeJSON(w, http.StatusOK, s.amqp.GetMessageStore().All())
}

func (s *Server) clearAMQPMessages(w http.ResponseWriter, r *http.Request) {
	if s.amqp != nil {
		s.amqp.GetMessageStore().Clear()
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

func (s *Server) listKafkaMessages(w http.ResponseWriter, r *http.Request) {
	if s.kafka == nil {
		writeJSON(w, http.StatusOK, []config.ProducedKafkaMessage{})
		return
	}
	writeJSON(w, http.StatusOK, s.kafka.GetMessageStore().All())
}

func (s *Server) clearKafkaMessages(w http.ResponseWriter, r *http.Request) {
	if s.kafka != nil {
		s.kafka.GetMessageStore().Clear()
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

func (s *Server) listSTOMPMessages(w http.ResponseWriter, r *http.Request) {
	if s.stomp == nil {
		writeJSON(w, http.StatusOK, []config.ReceivedSTOMPMessage{})
		return
	}
	writeJSON(w, http.StatusOK, s.stomp.GetMessageStore().All())
}

func (s *Server) clearSTOMPMessages(w http.ResponseWriter, r *http.Request) {
	if s.stomp != nil {
		s.stomp.GetMessageStore().Clear()
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}
