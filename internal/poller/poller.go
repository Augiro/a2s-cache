package poller

import (
	"bytes"
	"context"
	"fmt"
	"github.com/Augiro/a2s-cache/internal/util/packets"
	"go.uber.org/zap"
	"net"
	"time"
)

const PollTimeout = 3 * time.Second

// maxPollFailures is how many times in a row a query may fail before its cached response is dropped.
const maxPollFailures = 3

type Cache interface {
	SetInfoResponse(resp []byte)
	SetPlayersResponse(resp []byte)
}

type Poller struct {
	log   *zap.SugaredLogger
	ip    string
	port  int
	cache Cache

	// Consecutive failures per query.
	infoFailures    int
	playersFailures int
}

func New(log *zap.SugaredLogger, ip string, port int, cache Cache) *Poller {
	return &Poller{
		log:   log,
		ip:    ip,
		port:  port,
		cache: cache,
	}
}

func (p *Poller) Start(ctx context.Context) {
	// Do one initial poll straight away.
	p.poll()

	ticker := time.NewTicker(10 * time.Second)
	p.log.Info("started poller successfully")
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.poll()
		}
	}
}

// poll refreshes both cached responses. The queries are independent, so one failing does not affect the other.
func (p *Poller) poll() {
	p.refresh("A2S_INFO", packets.A2SInfoReq, false, p.cache.SetInfoResponse, &p.infoFailures)
	p.refresh("A2S_PLAYER", packets.A2SPlayerReq, true, p.cache.SetPlayersResponse, &p.playersFailures)
}

// refresh runs a single query and keeps track of its consecutive failures. Once maxPollFailures is reached,
// the cached response is dropped, so that we stop answering on behalf of a server that no longer does.
func (p *Poller) refresh(name string, req []byte, initialCH bool, store func([]byte), failures *int) {
	err := p.execQuery(name, req, initialCH, store)
	if err == nil {
		*failures = 0
		return
	}

	p.log.Errorf("%s poll failed: %v", name, err)

	*failures++
	if *failures == maxPollFailures {
		p.log.Warnf("%s failed %d times in a row, dropping cached response", name, *failures)
		store(nil)
	}
}

// execQuery executes a server query based on the req parameter, and passes the response to the store function.
// If initiaCH is true, we will append 0xffffffff to req, as is necessary for some queries.
func (p *Poller) execQuery(name string, req []byte, initialCH bool, store func([]byte)) error {
	p.log.Debugf("polling %s from server...", name)

	udpAddr, err := net.ResolveUDPAddr("udp4", fmt.Sprintf("%s:%d", p.ip, p.port))
	if err != nil {
		return fmt.Errorf("unable to resolve game server address: %w", err)
	}

	// A connection per query, so that a late reply to one query can't be read as the answer to another.
	conn, err := net.DialUDP("udp4", nil, udpAddr)
	if err != nil {
		return fmt.Errorf("unable to dial server over UDP: %w", err)
	}
	defer conn.Close()

	err = conn.SetDeadline(time.Now().Add(PollTimeout))
	if err != nil {
		return fmt.Errorf("unable to set deadline: %w", err)
	}

	// A2S_PLAYER needs to send 0xffffffff as challenge, if we want to get a challenge response
	// (gotta love inconsistent APIs).
	initialReq := req
	if initialCH {
		initialReq = append(bytes.Clone(req), 0xff, 0xff, 0xff, 0xff)
	}
	_, err = conn.Write(initialReq)
	if err != nil {
		return fmt.Errorf("unable to write to server over UDP: %w", err)
	}

	buf := make([]byte, 1024)
	n, _, err := conn.ReadFromUDP(buf)
	if err != nil {
		return fmt.Errorf("unable to read server over UDP: %w", err)
	}

	if n == 0 {
		return fmt.Errorf("received empty response from server")
	}

	if !bytes.Equal(buf[:5], packets.ChallengeResp) {
		return fmt.Errorf("did not get ChallengeResp from server (got %x)", buf[:5])
	}

	_, err = conn.Write(append(req, buf[5:n]...))
	if err != nil {
		return fmt.Errorf("unable to write to server over UDP: %w", err)
	}

	n, _, err = conn.ReadFromUDP(buf)
	if err != nil {
		return fmt.Errorf("unable to read from server over UDP: %w", err)
	}

	if n == 0 {
		return fmt.Errorf("received empty response from server")
	}

	store(bytes.Clone(buf[:n]))
	p.log.Debugf("successfully polled %s", name)
	return nil
}
