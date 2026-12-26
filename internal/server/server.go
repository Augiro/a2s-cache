package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/Augiro/a2s-cache/internal/util/packets"
	"github.com/Augiro/a2s-cache/internal/server/ratelimit"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"net"
	"time"
)

type challengeMap interface {
	Start(ctx context.Context)
	AddChallenge(key string) Challenge
	Validate(key string, ch Challenge) bool
}

type Cache interface {
	InfoResponse() []byte
	PlayersResponse() []byte
}

type Server struct {
	log         *zap.SugaredLogger
	ip          string
	port        int
	chMapInfo   challengeMap
	chMapPlayer challengeMap
	limiter     *ratelimit.Limiter
	cache       Cache
}

func New(log *zap.SugaredLogger, ip string, port int, cache Cache, rate float64, burst int) *Server {
	return &Server{
		log,
		ip,
		port,
		NewChallengeMap(log),
		NewChallengeMap(log),
		ratelimit.New(rate, burst),
		cache,
	}
}

func (s *Server) Start(ctx context.Context) error {
	pc, err := net.ListenPacket("udp4", fmt.Sprintf("%s:%d", s.ip, s.port))
	if err != nil {
		return fmt.Errorf("unable to listen for UDP packets: %w", err)
	}

	s.log.Info("started UDP server successfully")

	group, innerCTX := errgroup.WithContext(ctx)
	group.Go(func() error { s.chMapInfo.Start(innerCTX); return nil })
	group.Go(func() error { s.chMapPlayer.Start(innerCTX); return nil })
	group.Go(func() error {
		ticker := time.NewTicker(1 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-innerCTX.Done():
				return nil
			case <-ticker.C:
				s.limiter.Cleanup()
			}
		}
	})
	group.Go(func() error { return s.serve(pc) })

	// Shut down when the context closes, or when something went wrong. innerCTX covers both cases,
	// and closing the connection is what makes serve return.
	<-innerCTX.Done()
	s.log.Info("shutting down server...")
	err = pc.Close()
	if err != nil {
		s.log.Errorf("received error shutting down server: %v", err)
	}

	return group.Wait()
}

func (s *Server) serve(pc net.PacketConn) error {
	var (
		n    int
		addr net.Addr
		buf  = make([]byte, 1024)
		err  error
	)
	for {
		n, addr, err = pc.ReadFrom(buf)
		if err != nil {
			// The connection is closed on shutdown, which is not an error.
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			return fmt.Errorf("unable to read packet on UDP server: %w", err)
		}

		host, _, _ := net.SplitHostPort(addr.String())
		if !s.limiter.Allow(host) {
			s.log.Debugf("rate limit exceeded for %s", host)
			continue
		}

		// Check if A2S_INFO request without challenge
		if n == 25 && bytes.Equal(buf[:n], packets.A2SInfoReq) {
			s.log.Debug("A2S_INFO request received")
			go s.sendChallenge(pc, addr, s.chMapInfo)
			continue
		}

		// Check if A2S_INFO request with challenge
		if n == 29 && bytes.Equal(buf[:25], packets.A2SInfoReq) {
			s.log.Debug("A2S_INFO request with challenge received")
			challenge := make([]byte, 4)
			copy(challenge, buf[25:n])
			go s.respond(pc, addr, challenge, s.chMapInfo, s.cache.InfoResponse)
			continue
		}

		// Check if A2S_PLAYER request
		if n == 9 && bytes.Equal(buf[:5], packets.A2SPlayerReq) {
			if bytes.Equal(buf[5:n], packets.A2SPlayerChallengeSuffixTF2) || bytes.Equal(buf[5:n], packets.A2SPlayerChallengeSuffix) {
				s.log.Debug("A2S_PLAYER challenge request received")
				go s.sendChallenge(pc, addr, s.chMapPlayer)
				continue
			}

			s.log.Debug("A2S_PLAYER request received")
			challenge := make([]byte, 4)
			copy(challenge, buf[5:n])
			go s.respond(pc, addr, challenge, s.chMapPlayer, s.cache.PlayersResponse)
			continue
		}

		s.log.Debugf("received unknown packet: %x", buf[:n])
	}
}

func (s *Server) sendChallenge(pc net.PacketConn, addr net.Addr, chMap challengeMap) {
	ch := chMap.AddChallenge(addr.String())
	_, err := pc.WriteTo(append(bytes.Clone(packets.ChallengeResp), ch...), addr)
	if err != nil {
		s.log.Errorf("unable to send challenge response: %v", err)
	}
}

func (s *Server) respond(pc net.PacketConn, addr net.Addr, ch Challenge, chMap challengeMap, resp func() []byte) {
	if valid := chMap.Validate(addr.String(), ch); !valid {
		s.log.Debugf("invalid challenge received: %x", ch)
		return
	}

	// If we populated cache yet, drop packet.
	r := resp()
	if r == nil {
		return
	}

	_, err := pc.WriteTo(r, addr)
	if err != nil {
		s.log.Errorf("unable to send response: %v", err)
	}
}
