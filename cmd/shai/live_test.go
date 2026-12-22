// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"net"
	"os"
	"testing"
	"time"

	ouroboros "github.com/blinklabs-io/gouroboros"
	cs "github.com/blinklabs-io/gouroboros/protocol/chainsync"
	"github.com/blinklabs-io/gouroboros/protocol/common"
	"github.com/blinklabs-io/shai/internal/config"
	"github.com/blinklabs-io/shai/internal/oracle"
	"github.com/stretchr/testify/require"
)

func TestLiveConfiguration(t *testing.T) {
	cfg := config.Config{
		Network: "mainnet",
		Indexer: config.IndexerConfig{Address: "127.0.0.1:3001"},
		Oracle:  config.OracleConfig{APIAddress: "127.0.0.1:8090"},
	}
	require.NoError(t, validateLive(&cfg, "", ""))
	for _, change := range []func(*config.Config){
		func(c *config.Config) { c.Network = "preview" },
		func(c *config.Config) { c.Indexer.Address = "" },
		func(c *config.Config) { c.Indexer.SocketPath = "node.socket" },
		func(c *config.Config) { c.Wallet.Mnemonic = "reject" },
		func(c *config.Config) { c.Submit.Url = "reject" },
		func(c *config.Config) { c.Oracle.APIAddress = ":8090" },
	} {
		invalid := cfg
		change(&invalid)
		require.Error(t, validateLive(&invalid, "", ""))
	}
	require.Error(t, validateLive(&cfg, "cert", ""))
	cfg.Oracle.APIAddress = ":8443"
	require.NoError(t, validateLive(&cfg, "cert", "key"))
}

func TestLiveOnlyReconnectAtTip(t *testing.T) {
	t.Chdir(t.TempDir())
	listener, err := net.ListenTCP(
		"tcp",
		&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)},
	)
	require.NoError(t, err)
	defer func() { _ = listener.Close() }()
	require.NoError(t, listener.SetDeadline(time.Now().Add(20*time.Second)))
	feed, err := oracle.NewLiveFeed(
		[]config.Profile{config.Profiles["mainnet"]["minswap-v2"]},
	)
	require.NoError(t, err)
	pipe := livePipeline(listener.Addr().String(), feed)
	started := make(chan error, 1)
	go func() { started <- pipe.Start() }()
	defer func() { _ = pipe.Stop() }()
	for i := 0; i < 2; i++ {
		peer, err := listener.Accept()
		require.NoError(t, err)
		point := common.Point{
			Slot: 200000000 + uint64(i*500),
			Hash: bytes.Repeat([]byte{byte(i + 1)}, 32),
		}
		tip := cs.Tip{Point: point, BlockNumber: uint64(10000000 + i*25)}
		queries := make(chan []common.Point, 10)
		next := make(chan bool, 10)
		server, err := ouroboros.New(
			ouroboros.WithConnection(peer),
			ouroboros.WithServer(true),
			ouroboros.WithNodeToNode(true),
			ouroboros.WithNetworkMagic(764824073),
			ouroboros.WithChainSyncConfig(cs.NewConfig(
				cs.WithFindIntersectFunc(
					func(_ cs.CallbackContext, points []common.Point) (common.Point, cs.Tip, error) {
						queries <- points
						if len(points) == 0 {
							return common.Point{}, tip, cs.ErrIntersectNotFound
						}
						return point, tip, nil
					},
				),
				cs.WithRequestNextFunc(
					func(ctx cs.CallbackContext) error { next <- true; return ctx.Server.AwaitReply() },
				),
			)),
		)
		require.NoError(t, err)
		defer func() { _ = server.Close() }()
		select {
		case <-next:
		case <-time.After(6 * time.Second):
			t.Fatal("no RequestNext")
		}
		require.Len(t, queries, 2)
		require.Empty(t, <-queries)
		points := <-queries
		require.Equal(t, []common.Point{point}, points)
		t.Logf(
			"session %d: fresh tip %d intersected, no other points requested",
			i+1,
			point.Slot,
		)
		if i == 0 {
			select {
			case err := <-started:
				require.NoError(t, err)
			case <-time.After(5 * time.Second):
				t.Fatal("pipeline did not start")
			}
			require.NoError(t, peer.Close())
		}
	}
	files, err := os.ReadDir(".")
	require.NoError(t, err)
	require.Empty(t, files)
}
