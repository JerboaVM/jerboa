//go:build linux || (darwin && arm64) || (windows && amd64)

package vm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"strconv"
	"strings"
)

type fcResolver struct {
	Address string `json:"address"`
	Port    uint16 `json:"port"`
}

type fcHostPolicy struct {
	Version int                `json:"version"`
	Mode    string             `json:"mode,omitempty"`
	Egress  []nativeFCListener `json:"egress,omitempty"`
	// Listeners is only read to refuse it, whatever it holds (even []; null
	// is absent): a
	// VM's listeners come from its published ports.
	Listeners json.RawMessage `json:"listeners,omitempty"`
	DNS       *fcResolver     `json:"dns,omitempty"`
	// PublicEgress grants TCP and UDP to every public IPv4 address beside the
	// exact Egress rules: the Internet, but not the host's loopback or its
	// own interface addresses, nor private, shared, link-local or other
	// special-purpose networks (publicEgressAddress).
	PublicEgress bool `json:"public_egress,omitempty"`
}

// defaultFCPolicy is what guests may reach when the daemon was given no
// security object: public addresses, as QEMU guests do, through the daemon's
// resolver. The host and the networks around it stay out of reach; a
// supplied object replaces this entirely, {"version": 1} closing everything.
func (m *FirecrackerManager) defaultFCPolicy() fcHostPolicy {
	p := fcHostPolicy{Version: 1, PublicEgress: true}
	host, port, err := net.SplitHostPort(m.fcDefaultDNS)
	if n, perr := strconv.ParseUint(port, 10, 16); err == nil && perr == nil && n != 0 && concreteIPv4(host) {
		p.DNS = &fcResolver{Address: net.ParseIP(host).To4().String(), Port: uint16(n)}
	}
	return p
}

// permits reports whether a guest may open a connection to address:port.
func (p fcHostPolicy) permits(address string, port uint16, udp bool) bool {
	protocol := "tcp"
	if udp {
		protocol = "udp"
	}
	for _, e := range p.Egress {
		if e.Protocol == protocol && e.Address == address && e.Port == port {
			return true
		}
	}
	return p.PublicEgress && port != 0 && publicEgressAddress(address)
}

func (m *FirecrackerManager) sharedPolicy() (fcHostPolicy, error) {
	p := m.defaultFCPolicy()
	if len(m.fcSecurity) > 0 {
		var err error
		if p, err = parseSecurityPolicy(m.fcSecurity); err != nil {
			return p, err
		}
	}
	if err := checkSecurityPolicy(p); err != nil {
		return p, err
	}
	return p, nil
}

// parseSecurityPolicy decodes a supplied security object strictly: a field
// this daemon does not know (a misspelled "egres", say) would otherwise be
// dropped, and guests would run under a policy other than the one written.
func parseSecurityPolicy(data []byte) (fcHostPolicy, error) {
	p := fcHostPolicy{Version: 1}
	d := json.NewDecoder(bytes.NewReader(data))
	d.DisallowUnknownFields()
	if err := d.Decode(&p); err != nil {
		return p, fmt.Errorf("decode Spark security policy: %w", policyDecodeError(err))
	}
	if d.More() {
		return p, fmt.Errorf("decode Spark security policy: more than one JSON value")
	}
	return p, nil
}

// policyDecodeError says what is wrong with a policy in the terms of the
// file the user wrote: the field as a path (egress[0].port) and the kind of
// value it takes, rather than encoding/json's Go types (fcHostPolicy,
// uint16, []vm.nativeFCListener).
func policyDecodeError(err error) error {
	var syntax *json.SyntaxError
	var typ *json.UnmarshalTypeError
	switch {
	case errors.As(err, &syntax):
		return fmt.Errorf("not valid JSON (at byte %d): %s", syntax.Offset, strings.TrimPrefix(syntax.Error(), "json: "))
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return errors.New("not valid JSON: the file is empty or ends too early")
	case errors.As(err, &typ):
		field := policyFieldPath(typ.Field)
		if field == "" {
			return fmt.Errorf("the policy must be a JSON object, got %s", typ.Value)
		}
		return fmt.Errorf("%s must be %s, got %s", field, policyKind(typ.Type), typ.Value)
	}
	return errors.New(strings.TrimPrefix(err.Error(), "json: "))
}

// policyFieldPath writes encoding/json's dotted field (egress.0.port) as an
// index path (egress[0].port).
func policyFieldPath(field string) string {
	var b strings.Builder
	for i, part := range strings.Split(field, ".") {
		if _, err := strconv.Atoi(part); err == nil && i > 0 {
			b.WriteString("[" + part + "]")
			continue
		}
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(part)
	}
	return b.String()
}

// policyKind names the kind of JSON value a policy field takes.
func policyKind(t reflect.Type) string {
	switch t.Kind() {
	case reflect.Uint16:
		return "a whole number from 0 to 65535"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
		reflect.Uint, reflect.Uint8, reflect.Uint32, reflect.Uint64:
		return "a whole number"
	case reflect.String:
		return "a string"
	case reflect.Bool:
		return "true or false"
	case reflect.Slice, reflect.Array:
		return "a list"
	default:
		return "an object"
	}
}

// ValidateSecurityPolicy checks a --spark-security object when the daemon
// starts, with the same rules the first VM on a network applies, so a policy
// that would be refused or misread fails startup with the reason instead.
func ValidateSecurityPolicy(data []byte) error {
	p, err := parseSecurityPolicy(data)
	if err != nil {
		return err
	}
	return checkSecurityPolicy(p)
}

// maxPolicyEgress bounds the egress rules of a security policy.
const maxPolicyEgress = 64

// checkSecurityPolicy holds the one set of rules for a security policy,
// supplied or default: startup and shared networking both apply it.
func checkSecurityPolicy(p fcHostPolicy) error {
	if p.Version != 1 {
		return fmt.Errorf("the Spark security policy: version %d is not supported (want 1)", p.Version)
	}
	if p.Mode != "" && p.Mode != "hardened" {
		return fmt.Errorf("the Spark security policy: mode %q is not supported (want hardened, or leave it out)", p.Mode)
	}
	// Present with any value but null, which reads as absent (as it did
	// before the field was kept raw).
	if p.Listeners != nil && !bytes.Equal(bytes.TrimSpace(p.Listeners), []byte("null")) {
		return fmt.Errorf("the Spark security policy: listeners are not accepted; a VM's listeners come from its published ports (-p)")
	}
	if len(p.Egress) > maxPolicyEgress {
		return fmt.Errorf("the Spark security policy: %d egress rules, at most %d are allowed", len(p.Egress), maxPolicyEgress)
	}
	for i, e := range p.Egress {
		if (e.Protocol != "tcp" && e.Protocol != "udp") || !concreteIPv4(e.Address) || e.Port == 0 {
			return fmt.Errorf("the Spark security policy: egress[%d] must name protocol tcp or udp, one IPv4 address and a port, got %q %q %d",
				i, e.Protocol, e.Address, e.Port)
		}
	}
	if p.DNS != nil && (!concreteIPv4(p.DNS.Address) || p.DNS.Port == 0) {
		return fmt.Errorf("the Spark security policy: dns must name one IPv4 address and a port, got %q %d", p.DNS.Address, p.DNS.Port)
	}
	return nil
}

func concreteIPv4(value string) bool {
	ip := net.ParseIP(value).To4()
	return ip != nil && ip[0] != 0 && ip[0] < 224
}

func (m *FirecrackerManager) prepareFCHost(v *VM) (func(), error) {
	if v.Cfg.NetworkName == "" {
		// Without a Jerboa network the VMM's own slirp carries the traffic, so no
		// Jerboa link sees the frames: count bytes from the VMM's metrics instead.
		socket := m.vmSockPath(v.ID)
		v.mu.Lock()
		v.networkStats = func() (int64, int64) { return readNativeFCNetStats(socket) }
		v.mu.Unlock()
		return nil, nil
	}
	p, err := m.sharedPolicy()
	if err != nil {
		return nil, err
	}
	// Set once under the same mutex that protects group creation. The policy is
	// manager-wide and immutable while VMs run.
	m.nativeMu.Lock()
	m.nativeEgress = func(_, address string, port uint16, udp bool) bool { return p.permits(address, port, udp) }
	m.nativeMu.Unlock()
	return m.prepareHostVM(v)
}

func WithFCGuestDNS(fn func([]byte, string) ([]byte, error)) FCOption {
	return func(m *FirecrackerManager) { m.guestDNS = fn }
}

// GuestDNSUpstream is the external resolver of guests on a network: the
// supplied security object's, or the daemon's default without one. Service
// DNS remains local to the selected network.
func (m *FirecrackerManager) GuestDNSUpstream() (string, error) {
	p := m.defaultFCPolicy()
	if len(m.fcSecurity) > 0 {
		p = fcHostPolicy{Version: 1}
		if err := json.Unmarshal(m.fcSecurity, &p); err != nil {
			return "", fmt.Errorf("decode Spark security policy: %w", err)
		}
	}
	if p.DNS == nil {
		return "", nil
	}
	return net.JoinHostPort(p.DNS.Address, strconv.Itoa(int(p.DNS.Port))), nil
}
