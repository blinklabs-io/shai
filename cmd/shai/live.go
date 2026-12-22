// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/blinklabs-io/adder/input/chainsync"
	"github.com/blinklabs-io/adder/output/embedded"
	"github.com/blinklabs-io/adder/pipeline"
	"github.com/blinklabs-io/shai/internal/config"
	"github.com/blinklabs-io/shai/internal/logging"
	"github.com/blinklabs-io/shai/internal/oracle"
)

func livePipeline(address string, feed *oracle.LiveFeed) *pipeline.Pipeline {
	pipe := pipeline.New()
	pipe.AddInput(chainsync.New(
		chainsync.WithNetwork("mainnet"),
		chainsync.WithAddress(address),
		chainsync.WithIntersectTip(true),
		chainsync.WithAutoReconnect(true),
		chainsync.WithReconnectCallback(feed.Reset),
		chainsync.WithLogger(logging.GetLogger()),
	))
	pipe.AddOutput(embedded.New(embedded.WithCallbackFunc(feed.Observe)))
	return pipe
}

func validateLive(cfg *config.Config, cert, key string) error {
	if cfg.Network != "mainnet" {
		return errors.New("live prices require mainnet")
	}
	if cfg.Indexer.Address == "" || cfg.Indexer.SocketPath != "" {
		return errors.New("set INDEXER_TCP_ADDRESS to the Mainnet relay")
	}
	if cfg.Wallet.Mnemonic != "" || cfg.Submit != (config.SubmitConfig{}) {
		return errors.New(
			"wallet and submit settings are not allowed in oracle-only mode",
		)
	}
	if (cert == "") != (key == "") {
		return errors.New("provide both oracle TLS certificate and key")
	}
	host, _, err := net.SplitHostPort(cfg.Oracle.APIAddress)
	if err != nil {
		return fmt.Errorf("oracle API address: %w", err)
	}
	if cert == "" && !net.ParseIP(host).IsLoopback() {
		return errors.New(
			"use a loopback ORACLE_API_ADDRESS or configure oracle TLS",
		)
	}
	return nil
}

func runLive(cfg *config.Config, cert, key string) error {
	if err := validateLive(cfg, cert, key); err != nil {
		return err
	}
	feed, err := oracle.NewLiveFeed(config.GetProfiles())
	if err != nil {
		return err
	}
	handler, stop := feed.Handler()
	defer stop()
	server := &http.Server{
		Addr:              cfg.Oracle.APIAddress,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	listener, err := net.Listen("tcp", server.Addr)
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	if cert != "" {
		pair, err := tls.LoadX509KeyPair(cert, key)
		if err != nil {
			return err
		}
		listener = tls.NewListener(
			listener,
			&tls.Config{
				MinVersion:   tls.VersionTLS12,
				Certificates: []tls.Certificate{pair},
			},
		)
	}
	pipe := livePipeline(cfg.Indexer.Address, feed)
	if err := pipe.Start(); err != nil {
		return err
	}
	defer func() { _ = pipe.Stop() }()
	defer func() { _ = server.Close() }()
	logging.GetLogger().
		Info("live Mainnet oracle started", "address", server.Addr)
	done := make(chan error, 1)
	go func() { done <- server.Serve(listener) }()
	return waitLive(pipe, done)
}

func waitLive(pipe *pipeline.Pipeline, done <-chan error) error {
	// Forwarding on ErrorChan can stop before the terminal error arrives.
	select {
	case <-pipe.Failed():
		return pipe.Failure()
	case err := <-done:
		return err
	case err := <-pipe.ErrorChan():
		if err == nil {
			return errors.New("live ChainSync stopped")
		}
		return err
	}
}
