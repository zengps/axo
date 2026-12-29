package axo

// Profile samples are startup-only, first-handshake measurements. The listener
// never completes TLS, so neither capture headers, credentials nor request bodies
// can be sent. A numeric loopback target may omit SNI; this is not an observation
// of an upstream request or a resumed production connection.

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime/debug"
	"strings"
	"time"

	"github.com/looplj/axonhub/internal/egress"
	"github.com/looplj/axonhub/internal/egress/plainstats"
	"github.com/looplj/axonhub/internal/egress/profiles"
	"github.com/looplj/axonhub/internal/egress/wire"
	"github.com/looplj/axonhub/internal/log"
)

const profileSampleTimeout = 3 * time.Second

type profileSampleKey struct {
	hello string
	alpn  string
}

// Include the complete transport input, not its JA3 or profile ID. Length-prefixed
// ALPN values preserve order and boundaries even for protocols containing NULs.
func profileSampleKeyFor(entry profiles.Entry) profileSampleKey {
	var alpn strings.Builder
	length := 0
	for _, protocol := range entry.ALPN {
		length += 8 + len(protocol)
	}
	alpn.Grow(length)
	var size [8]byte
	for _, protocol := range entry.ALPN {
		binary.BigEndian.PutUint64(size[:], uint64(len(protocol)))
		alpn.Write(size[:])
		alpn.WriteString(protocol)
	}
	return profileSampleKey{hello: entry.ClientHelloHex, alpn: alpn.String()}
}

// The returned map is immutable after runtime publication. Failures are cached
// too: opening the panel must never retry a failed handshake or create identity.
func measureUTLSProfiles(entries []profiles.Entry) map[string]plainstats.Capture {
	samples := make(map[string]plainstats.Capture)
	cache := make(map[profileSampleKey]plainstats.Capture)
	for _, entry := range entries {
		if !entry.UsesUTLS() {
			continue
		}
		key := profileSampleKeyFor(entry)
		sample, ok := cache[key]
		if !ok {
			sample = measureUTLSProfile(entry)
			cache[key] = sample
		}
		samples[entry.ID] = sample
	}
	return samples
}

func measureUTLSProfile(entry profiles.Entry) (sample plainstats.Capture) {
	sample.Done = true
	// uTLS can reject a preset with a panic. Keep that failure local rather than
	// aborting service startup; no identity or production transport is involved.
	defer func() {
		if fault := recover(); fault != nil {
			log.Error(context.Background(), "local profile measurement crashed",
				log.String("profile_id", entry.ID), log.String("panic", fmt.Sprint(fault)),
				log.String("stack", string(debug.Stack())))
			sample = plainstats.Capture{Done: true, Err: "Local profile measurement crashed; see service log"}
		}
	}()

	// Match PersonaFactory's decoding exactly. An empty hello must not silently
	// fall back to crypto/tls and be labelled as a measured Claude uTLS profile.
	hello, err := hex.DecodeString(entry.ClientHelloHex)
	if err != nil {
		sample.Err = "Local profile sample: invalid ClientHello hex"
		return sample
	}
	if len(hello) == 0 {
		sample.Err = "Local profile sample: ClientHello is missing"
		return sample
	}
	record, err := captureProfileHello(hello, entry.ALPN)
	if err != nil {
		sample.Err = err.Error()
		return sample
	}
	fingerprint, err := wire.FingerprintHello(record)
	if err != nil {
		sample.Err = fmt.Sprintf("Local profile sample: fingerprint emitted ClientHello: %v", err)
		return sample
	}
	sample.JA3, sample.JA3String, sample.JA4 = fingerprint.JA3, fingerprint.JA3String, fingerprint.JA4
	sample.ALPN = fingerprint.ALPN
	return sample
}

func setProfileObservation(view *ProfileView, sample plainstats.Capture) {
	view.ObservedError = sample.Err
	if sample.Done && sample.Err == "" && (sample.JA3 != "" || sample.JA4 != "") {
		view.ObservedJA3, view.ObservedJA3String, view.ObservedJA4 = sample.JA3, sample.JA3String, sample.JA4
		view.ObservedALPN = append(view.ObservedALPN, sample.ALPN...)
		view.ObservedSource = "local-profile-sample"
	}
}

func captureProfileHello(hello []byte, alpn []string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), profileSampleTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	sender, err := wire.New(wire.Config{
		ClientHello: hello,
		ALPN:        alpn,
		// Only this disposable sample skips verification: its listener sends no
		// certificate and the IP target is not an SNI hostname. Production TLS
		// versions, ALPN, verification, proxies and identities remain untouched.
		InsecureSkipVerify:     true,
		DialTimeout:            profileSampleTimeout,
		TLSHandshakeTimeout:    profileSampleTimeout,
		ResponseHeaderTimeout:  profileSampleTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("Local profile sample: construct wire client: %w", err)
	}
	defer sender.CloseIdleConnections()

	listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, fmt.Errorf("Local profile sample: loopback listener: %w", err)
	}
	defer listener.Close()
	records := make(chan profileRecordResult, 1)
	go func() {
		var result profileRecordResult
		defer func() {
			if fault := recover(); fault != nil {
				log.Error(ctx, "local profile record reader crashed",
					log.String("panic", fmt.Sprint(fault)), log.String("stack", string(debug.Stack())))
				result = profileRecordResult{err: errors.New("Local profile sample: record reader crashed; see service log")}
			}
			records <- result
		}()
		result = readProfileHelloRecord(listener, deadline)
	}()

	host := listener.Addr().String()
	response, sendErr := sender.Send(ctx, &egress.Request{
		Method: "GET", Scheme: "https", Host: host, Target: "/",
		Headers: []egress.Header{{Name: "Host", Value: host}},
	})
	if response != nil {
		_ = response.Body.Close()
	}
	// Also unblock Accept when the client failed before it could connect. A
	// successfully read hello is valid even though Send then returns EOF.
	_ = listener.Close()
	select {
	case result := <-records:
		if result.err != nil && sendErr != nil {
			return nil, fmt.Errorf("Local profile sample: loopback send: %w; capture: %v", sendErr, result.err)
		}
		return result.record, result.err
	case <-ctx.Done():
		return nil, errors.New("Local profile sample: loopback hello capture timed out")
	}
}

type profileRecordResult struct {
	record []byte
	err    error
}

// Read exactly the first record and close before any server handshake or HTTP
// exchange. Accept and read share one deadline, not separate three-second waits.
func readProfileHelloRecord(listener *net.TCPListener, deadline time.Time) profileRecordResult {
	if err := listener.SetDeadline(deadline); err != nil {
		return profileRecordResult{err: fmt.Errorf("Local profile sample: set accept deadline: %w", err)}
	}
	conn, err := listener.Accept()
	if err != nil {
		return profileRecordResult{err: fmt.Errorf("Local profile sample: accept loopback probe: %w", err)}
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(deadline); err != nil {
		return profileRecordResult{err: fmt.Errorf("Local profile sample: set read deadline: %w", err)}
	}
	var header [5]byte
	if _, err := io.ReadFull(conn, header[:]); err != nil {
		return profileRecordResult{err: fmt.Errorf("Local profile sample: read hello header: %w", err)}
	}
	if header[0] != 22 {
		return profileRecordResult{err: fmt.Errorf("Local profile sample: record type %d is not a handshake", header[0])}
	}
	length := int(binary.BigEndian.Uint16(header[3:5]))
	if length == 0 {
		return profileRecordResult{err: errors.New("Local profile sample: hello record is empty")}
	}
	record := make([]byte, 5+length)
	copy(record, header[:])
	if _, err := io.ReadFull(conn, record[5:]); err != nil {
		return profileRecordResult{err: fmt.Errorf("Local profile sample: read hello record: %w", err)}
	}
	return profileRecordResult{record: record}
}
