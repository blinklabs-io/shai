package main

import (
	"flag"
	"fmt"
	"net/http"
	_ "net/http/pprof"
	"os"

	"github.com/blinklabs-io/shai/batch/geniusyield"
	"github.com/blinklabs-io/shai/internal/config"
	"github.com/blinklabs-io/shai/internal/indexer"
	"github.com/blinklabs-io/shai/internal/logging"
	"github.com/blinklabs-io/shai/internal/node"
	"github.com/blinklabs-io/shai/internal/oracle"
	"github.com/blinklabs-io/shai/internal/spectrum"
	"github.com/blinklabs-io/shai/internal/storage"
	"github.com/blinklabs-io/shai/internal/txsubmit"
	"github.com/blinklabs-io/shai/internal/version"
	"github.com/blinklabs-io/shai/internal/wallet"
	_ "go.uber.org/automaxprocs"
)

const (
	programName = "shai"
)

var cmdlineFlags struct {
	configFile      string
	version         bool
	oracleOnly      bool
	tlsCert, tlsKey string
}

func main() {
	flag.StringVar(
		&cmdlineFlags.configFile,
		"config",
		"",
		"path to config file to load",
	)
	flag.BoolVar(&cmdlineFlags.version, "version", false, "show version")
	flag.BoolVar(&cmdlineFlags.oracleOnly, "oracle-only", false, "follow live Mainnet pools without starting a wallet, node or transaction submission")
	flag.StringVar(&cmdlineFlags.tlsCert, "oracle-tls-cert", "", "live oracle server certificate")
	flag.StringVar(&cmdlineFlags.tlsKey, "oracle-tls-key", "", "live oracle server private key")
	flag.Parse()

	if cmdlineFlags.version {
		fmt.Printf("%s %s\n", programName, version.GetVersionString())
		os.Exit(0)
	}

	// Load config
	cfg, err := config.Load(cmdlineFlags.configFile)
	if err != nil {
		fmt.Printf("Failed to load config: %s\n", err)
		os.Exit(1)
	}

	// Configure logging
	logging.Configure()
	logger := logging.GetLogger()

	if cmdlineFlags.oracleOnly || cfg.Indexer.LiveOnly {
		if err := runLive(cfg, cmdlineFlags.tlsCert, cmdlineFlags.tlsKey); err != nil {
			logger.Error("live oracle stopped", "error", err)
			os.Exit(1)
		}
		return
	}
	if cmdlineFlags.tlsCert != "" || cmdlineFlags.tlsKey != "" {
		logger.Error("oracle TLS requires --oracle-only")
		os.Exit(1)
	}

	// Start debug listener
	if cfg.Debug.ListenPort > 0 {
		logger.Info(
			"starting debug listener",
			"address",
			cfg.Debug.ListenAddress,
			"port",
			cfg.Debug.ListenPort,
		)
		go func() {
			err := http.ListenAndServe(
				fmt.Sprintf(
					"%s:%d",
					cfg.Debug.ListenAddress,
					cfg.Debug.ListenPort,
				),
				nil,
			)
			if err != nil {
				logger.Error("failed to start debug listener", "error", err)
				os.Exit(1)
			}
		}()
	}

	// Load storage
	if err := storage.GetStorage().Load(); err != nil {
		logger.Error("failed to load storage", "error", err)
		os.Exit(1)
	}

	// Setup wallet
	wallet.Setup()
	bursa := wallet.GetWallet()
	logger.Info("loaded mnemonic for address", "address", bursa.PaymentAddress)

	// Initialize indexer and node
	idx := indexer.New()
	n := node.New(idx)
	var oracles []*oracle.Oracle
	var lendingOracles []*oracle.LendingOracle
	var lendingStorage *oracle.LendingStorage
	var djedOracle *oracle.DjedOracle

	// Setup profiles
	for _, profile := range config.GetProfiles() {
		switch profile.Type {
		case config.ProfileTypeSpectrum:
			logger.Info(
				"initializing profile",
				"name",
				profile.Name,
				"type",
				"Spectrum",
			)
			_ = spectrum.New(
				idx,
				n,
				profile.Name,
				profile.Config.(config.SpectrumProfileConfig),
			)
		case config.ProfileTypeGeniusYield:
			gyCfg, ok := profile.Config.(config.GeniusYieldProfileConfig)
			if !ok {
				logger.Error(
					"invalid GeniusYield profile config",
					"profile",
					profile.Name,
				)
				os.Exit(1)
			}
			logger.Info(
				"initializing profile",
				"name",
				profile.Name,
				"type",
				"GeniusYield",
			)
			_ = geniusyield.New(
				idx,
				n,
				profile.Name,
				gyCfg,
			)
		case config.ProfileTypeOracle:
			oracleCfg, ok := profile.Config.(config.OracleProfileConfig)
			if !ok {
				logger.Error(
					"invalid oracle profile config",
					"profile",
					profile.Name,
				)
				os.Exit(1)
			}
			oracles = append(
				oracles,
				startOracleProfile(
					idx,
					&profile,
					getOracleParser(oracleCfg.Protocol),
					"Oracle",
					oracleCfg.Protocol,
				),
			)
		case config.ProfileTypeSynthetics:
			synthCfg, ok := profile.Config.(config.SyntheticsProfileConfig)
			if !ok {
				logger.Error(
					"invalid synthetics profile config",
					"profile",
					profile.Name,
				)
				os.Exit(1)
			}
			oracles = append(
				oracles,
				startOracleProfile(
					idx,
					&profile,
					getSyntheticsParser(synthCfg.Protocol),
					"Synthetics",
					synthCfg.Protocol,
				),
			)
		case config.ProfileTypeOrderbook:
			orderbookCfg, ok := profile.Config.(config.OrderbookProfileConfig)
			if !ok {
				logger.Error(
					"invalid orderbook profile config",
					"profile",
					profile.Name,
				)
				os.Exit(1)
			}
			oracles = append(
				oracles,
				startOracleProfile(
					idx,
					&profile,
					getOrderbookParser(orderbookCfg.Protocol),
					"Orderbook",
					orderbookCfg.Protocol,
				),
			)
		case config.ProfileTypeBonds:
			bondsCfg, ok := profile.Config.(config.BondsProfileConfig)
			if !ok {
				logger.Error(
					"invalid bonds profile config",
					"profile",
					profile.Name,
				)
				os.Exit(1)
			}
			oracles = append(
				oracles,
				startOracleProfile(
					idx,
					&profile,
					getBondsParser(bondsCfg.Protocol),
					"Bonds",
					bondsCfg.Protocol,
				),
			)
		case config.ProfileTypeLending:
			lendingCfg, ok := profile.Config.(config.LendingProfileConfig)
			if !ok {
				logger.Error(
					"invalid lending profile config",
					"profile",
					profile.Name,
				)
				os.Exit(1)
			}
			logger.Info(
				"initializing profile",
				"name",
				profile.Name,
				"type",
				"Lending",
				"protocol",
				lendingCfg.Protocol,
			)
			parser := getLendingParser(lendingCfg.Protocol)
			if parser == nil {
				logger.Error(
					"unknown lending protocol",
					"protocol",
					lendingCfg.Protocol,
				)
				os.Exit(1)
			}
			if lendingStorage == nil {
				var err error
				lendingStorage, err = oracle.NewLendingStorage()
				if err != nil {
					logger.Error(
						"failed to open lending storage",
						"error",
						err,
					)
					os.Exit(1)
				}
			}
			o := oracle.NewLendingOracle(idx, &profile, parser, lendingStorage)
			if err := o.Start(); err != nil {
				logger.Error(
					"failed to start lending oracle",
					"error",
					err,
					"profile",
					profile.Name,
				)
				os.Exit(1)
			}
			lendingOracles = append(lendingOracles, o)
		case config.ProfileTypeDjed:
			djedCfg, ok := profile.Config.(config.DjedProfileConfig)
			if !ok {
				logger.Error(
					"invalid Djed profile config",
					"profile",
					profile.Name,
				)
				os.Exit(1)
			}
			if djedCfg.OracleAddress == "" {
				logger.Error(
					"Djed oracle address is required",
					"profile",
					profile.Name,
				)
				os.Exit(1)
			}
			if djedOracle != nil {
				logger.Error("multiple Djed profiles are not supported")
				os.Exit(1)
			}
			djedOracle = oracle.NewDjedOracle(
				idx,
				cfg.Network,
				djedCfg.OracleAddress,
				storage.GetStorage(),
			)
			if err := djedOracle.Start(); err != nil {
				logger.Error(
					"failed to start Djed oracle",
					"error",
					err,
				)
				os.Exit(1)
			}
		case config.ProfileTypeNone:
			logger.Error("profile type none given")
			os.Exit(1)
		default:
			logger.Error("unknown profile type", "name", profile.Name)
			os.Exit(1)
		}
	}

	// Start Oracle API if enabled and at least one API-backed profile is active
	if cfg.Oracle.APIEnabled {
		if len(oracles) == 0 && len(lendingOracles) == 0 {
			logger.Warn(
				"oracle API enabled but no API-backed profiles initialized; API server not started",
			)
		} else {
			var apiHandlers []oracle.APIHandlerRegistrar
			if len(oracles) > 0 {
				apiHandlers = append(
					apiHandlers,
					oracle.NewMultiOracleAPI(oracles),
				)
			}
			if len(lendingOracles) > 0 {
				apiHandlers = append(
					apiHandlers,
					oracle.NewMultiLendingOracleAPI(lendingOracles),
				)
			}
			go func() {
				if err := oracle.StartAPIServer(
					cfg.Oracle.APIAddress,
					apiHandlers...,
				); err != nil {
					logger.Error("oracle API server failed", "error", err)
					os.Exit(1)
				}
			}()
		}
	}

	// Start node
	if err := n.Start(); err != nil {
		logger.Error("failed to start node", "error", err)
		os.Exit(1)
	}

	// Start TxSubmit
	if err := txsubmit.Start(n); err != nil {
		logger.Error("failed to start TxSubmit", "error", err)
		os.Exit(1)
	}

	// Start indexer
	if err := idx.Start(); err != nil {
		logger.Error("failed to start indexer", "error", err)
		os.Exit(1)
	}

	// Wait forever
	select {}
}

func startOracleProfile(
	idx *indexer.Indexer,
	profile *config.Profile,
	parser oracle.PoolParser,
	profileType string,
	protocol string,
) *oracle.Oracle {
	logger := logging.GetLogger()
	logger.Info(
		"initializing profile",
		"name",
		profile.Name,
		"type",
		profileType,
		"protocol",
		protocol,
	)
	if parser == nil {
		logger.Error(
			"unknown oracle profile protocol",
			"type",
			profileType,
			"protocol",
			protocol,
		)
		os.Exit(1)
	}
	o := oracle.New(idx, profile, parser)
	if err := o.Start(); err != nil {
		logger.Error(
			"failed to start oracle profile",
			"error",
			err,
			"profile",
			profile.Name,
			"type",
			profileType,
		)
		os.Exit(1)
	}
	return o
}

// getOracleParser returns the appropriate parser for an oracle protocol
func getOracleParser(protocol string) oracle.PoolParser {
	switch protocol {
	case "minswap-v1":
		return oracle.NewMinswapV1Parser()
	case "minswap-v2", "minswap":
		return oracle.NewMinswapV2Parser()
	case "sundaeswap-v1":
		return oracle.NewSundaeSwapV1Parser()
	case "sundaeswap-v3", "sundaeswap":
		return oracle.NewSundaeSwapV3Parser()
	case "splash-v1", "splash":
		return oracle.NewSplashV1Parser()
	case "wingriders-v2", "wingriders":
		return oracle.NewWingRidersV2Parser()
	case "vyfi":
		return oracle.NewVyFiParser()
	case "cswap":
		return oracle.NewCSwapParser()
	case "geniusyield":
		return oracle.NewGeniusYieldParser()
	default:
		return nil
	}
}

// getSyntheticsParser returns the appropriate parser for a synthetics protocol.
func getSyntheticsParser(protocol string) oracle.PoolParser {
	switch protocol {
	case "indigo":
		return oracle.NewIndigoParser()
	case "butane":
		return oracle.NewButaneParser()
	default:
		return nil
	}
}

// getOrderbookParser returns the appropriate parser for an order-book protocol.
func getOrderbookParser(protocol string) oracle.PoolParser {
	switch protocol {
	case "geniusyield":
		return oracle.NewGeniusYieldParser()
	default:
		return nil
	}
}

// getBondsParser returns the appropriate parser for a bonds protocol.
func getBondsParser(protocol string) oracle.PoolParser {
	switch protocol {
	case "optim":
		return oracle.NewOptimParser()
	default:
		return nil
	}
}

// getLendingParser returns the appropriate parser for a lending protocol.
func getLendingParser(protocol string) oracle.LendingParser {
	return oracle.GetLendingParser(protocol)
}
