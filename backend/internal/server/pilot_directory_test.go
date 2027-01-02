package server

import (
	"bufio"
	"crypto/tls"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/auth"
)

// A loopback directory with a single replaceable record. The real LDAP
// client performs TLS verification, binds, subtree search and DN lookup.
type pilotLDAPRecord struct {
	name, entryUUID string
	groups          []string
}
type pilotDirectory struct {
	record   atomic.Pointer[pilotLDAPRecord]
	config   auth.LDAPProviderConfig
	password string
}

func newPilotDirectory(t *testing.T) *pilotDirectory {
	t.Helper()
	// Reuse the standard library's test-only localhost certificate.
	fixture := httptest.NewTLSServer(http.NotFoundHandler())
	defer fixture.Close()
	ca := t.TempDir() + "/ca.pem"
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: fixture.Certificate().Raw}), 0600); err != nil {
		t.Fatal(err)
	}
	listener, err := tls.Listen("tcp4", "127.0.0.1:0", fixture.TLS.Clone())
	if err != nil {
		t.Fatal(err)
	}
	d := &pilotDirectory{
		password: uuid.NewString(),
		config: auth.LDAPProviderConfig{
			ID: "directory", URL: "ldaps://" + listener.Addr().String(), CACertPath: ca,
			BindDN: "cn=lookup,dc=test", BindPassword: uuid.NewString(),
			UserBaseDN: "ou=people,dc=test", UserFilter: "(uid={0})", ImmutableIDAttr: "entryUUID",
		},
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			c, err := listener.Accept()
			if err != nil {
				return
			}
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))
			err = d.serve(c)
			_ = c.Close()
			if err != nil && !errors.Is(err, io.EOF) {
				t.Errorf("test directory protocol: %v", err)
			}
		}
	}()
	t.Cleanup(func() { _ = listener.Close(); <-done })
	return d
}

type pilotLDAPMessage struct {
	ID        int
	Operation asn1.RawValue
}
type pilotLDAPAttribute struct {
	Name   []byte
	Values [][]byte `asn1:"set"`
}

// Read one definite-length LDAPMessage. Only short test packets are accepted.
func readPilotLDAP(r *bufio.Reader) (pilotLDAPMessage, error) {
	var m pilotLDAPMessage
	header, err := r.Peek(2)
	if err != nil {
		return m, err
	}
	size, offset := int(header[1]), 2
	if size >= 128 {
		offset += size - 128
		if offset < 3 || offset > 4 {
			return m, errors.New("invalid LDAP length")
		}
		header, err = r.Peek(offset)
		if err != nil {
			return m, err
		}
		size = 0
		for _, n := range header[2:] {
			size = size*256 + int(n)
		}
	}
	if size > 4096 {
		return m, errors.New("oversized LDAP message")
	}
	frame := make([]byte, size+offset)
	if _, err = io.ReadFull(r, frame); err != nil {
		return m, err
	}
	_, err = asn1.Unmarshal(frame, &m)
	return m, err
}

func (d *pilotDirectory) serve(c net.Conn) error {
	r := bufio.NewReader(c)
	serviceBound := false
	entry := d.record.Load()
	if entry == nil {
		return errors.New("missing directory record")
	}
	dn := "uid=" + entry.name + "," + d.config.UserBaseDN
	for {
		m, err := readPilotLDAP(r)
		if err != nil {
			return err
		}
		send := func(tag int, value any) error {
			body, err := asn1.MarshalWithParams(value, fmt.Sprintf("application,tag:%d", tag))
			if err != nil {
				return err
			}
			message, err := asn1.Marshal(pilotLDAPMessage{m.ID, asn1.RawValue{FullBytes: body}})
			if err != nil {
				return err
			}
			_, err = c.Write(message)
			return err
		}
		result := func(tag, code int) error {
			return send(tag, struct {
				Code            asn1.Enumerated
				Matched, Detail []byte
			}{Code: asn1.Enumerated(code)})
		}
		switch m.Operation.Tag {
		case 0: // simple bind
			var bind struct {
				Version  int
				DN       []byte
				Password []byte `asn1:"tag:0"`
			}
			if _, err := asn1.UnmarshalWithParams(m.Operation.FullBytes, &bind, "application,tag:0"); err != nil {
				return err
			}
			serviceBound = string(bind.DN) == d.config.BindDN && string(bind.Password) == d.config.BindPassword
			code := 49
			if serviceBound || string(bind.DN) == dn && string(bind.Password) == d.password {
				code = 0
			}
			if err := result(1, code); err != nil {
				return err
			}
		case 2:
			return nil // unbind
		case 3: // search
			var q struct {
				Base           []byte
				Scope, Deref   asn1.Enumerated
				Limit, Timeout int
				TypesOnly      bool
				Filter         asn1.RawValue
				Attributes     [][]byte
			}
			if _, err := asn1.UnmarshalWithParams(m.Operation.FullBytes, &q, "application,tag:3"); err != nil {
				return err
			}
			if !serviceBound {
				return result(5, 50)
			}
			// A sign-in searches for uid. Refresh looks up the original DN.
			match := q.Scope == 0 && string(q.Base) == dn && q.Filter.Tag == 7
			if q.Scope == 2 && string(q.Base) == d.config.UserBaseDN && q.Filter.Tag == 3 {
				var field, value []byte
				rest, err := asn1.Unmarshal(q.Filter.Bytes, &field)
				if err != nil {
					return err
				}
				if _, err = asn1.Unmarshal(rest, &value); err != nil {
					return err
				}
				match = string(field) == "uid" && string(value) == entry.name
			}
			if match {
				var attrs []pilotLDAPAttribute
				add := func(name string, values ...string) {
					if len(values) == 0 || !slices.ContainsFunc(q.Attributes, func(a []byte) bool { return string(a) == name }) {
						return
					}
					a := pilotLDAPAttribute{Name: []byte(name)}
					for _, v := range values {
						a.Values = append(a.Values, []byte(v))
					}
					attrs = append(attrs, a)
				}
				add("uid", entry.name)
				add("cn", entry.name)
				add("entryUUID", entry.entryUUID)
				add("memberOf", entry.groups...)
				if err := send(4, struct {
					DN         []byte
					Attributes []pilotLDAPAttribute
				}{[]byte(dn), attrs}); err != nil {
					return err
				}
			}
			if err := result(5, 0); err != nil {
				return err
			}
		default:
			return errors.New("unexpected LDAP operation")
		}
	}
}
