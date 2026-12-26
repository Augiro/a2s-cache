package poller

import (
	"bytes"
	"net"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/Augiro/a2s-cache/internal/cache"
	"github.com/Augiro/a2s-cache/internal/util/packets"
)

var (
	infoResp    = []byte{0xff, 0xff, 0xff, 0xff, 0x49, 0x01}
	playersResp = []byte{0xff, 0xff, 0xff, 0xff, 0x44, 0x00}
)

type fakeGameServer struct {
	infoDown    atomic.Bool
	playersDown atomic.Bool
}

// startFakeGameServer runs a game server on loopback. A query marked as down gets a garbage reply,
// which makes the poll fail straight away instead of waiting for PollTimeout.
func startFakeGameServer(t *testing.T) (*fakeGameServer, int) {
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { pc.Close() })

	f := &fakeGameServer{}
	go func() {
		buf := make([]byte, 1024)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}

			isInfo := bytes.HasPrefix(buf[:n], packets.A2SInfoReq)
			down, resp, challengedLen := &f.playersDown, playersResp, 9
			if isInfo {
				down, resp, challengedLen = &f.infoDown, infoResp, 29
			}

			switch {
			case down.Load():
				resp = []byte("garbage")
			case n != challengedLen || bytes.HasSuffix(buf[:n], []byte{0xff, 0xff, 0xff, 0xff}):
				resp = append(bytes.Clone(packets.ChallengeResp), 0x01, 0x02, 0x03, 0x04)
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()

	return f, pc.LocalAddr().(*net.UDPAddr).Port
}

func setup(t *testing.T) (*fakeGameServer, *cache.Cache, *Poller) {
	f, port := startFakeGameServer(t)
	c := cache.New()
	return f, c, New(zap.NewNop().Sugar(), "127.0.0.1", port, c)
}

func Test_poll(t *testing.T) {
	t.Run("should drop responses only after maxPollFailures in a row", func(t *testing.T) {
		f, c, p := setup(t)
		p.poll()
		f.infoDown.Store(true)
		f.playersDown.Store(true)

		for range maxPollFailures - 1 {
			p.poll()
		}
		assert.Equal(t, infoResp, c.InfoResponse())
		assert.Equal(t, playersResp, c.PlayersResponse())

		p.poll()
		assert.Nil(t, c.InfoResponse())
		assert.Nil(t, c.PlayersResponse())
	})

	t.Run("should reset the failure count on success", func(t *testing.T) {
		f, c, p := setup(t)
		p.poll()

		for range 2 {
			f.infoDown.Store(true)
			for range maxPollFailures - 1 {
				p.poll()
			}
			f.infoDown.Store(false)
			p.poll()
		}

		assert.Equal(t, infoResp, c.InfoResponse())
	})

	t.Run("should cache responses again once the server recovers", func(t *testing.T) {
		f, c, p := setup(t)
		f.infoDown.Store(true)
		f.playersDown.Store(true)
		for range maxPollFailures + 1 {
			p.poll()
		}

		f.infoDown.Store(false)
		f.playersDown.Store(false)
		p.poll()

		assert.Equal(t, infoResp, c.InfoResponse())
		assert.Equal(t, playersResp, c.PlayersResponse())
	})

	t.Run("should handle the queries independently", func(t *testing.T) {
		f, c, p := setup(t)
		p.poll()

		f.playersDown.Store(true)
		for range maxPollFailures {
			p.poll()
		}
		assert.Equal(t, infoResp, c.InfoResponse())
		assert.Nil(t, c.PlayersResponse())

		f.playersDown.Store(false)
		f.infoDown.Store(true)
		for range maxPollFailures {
			p.poll()
		}
		assert.Nil(t, c.InfoResponse())
		assert.Equal(t, playersResp, c.PlayersResponse())
	})
}
