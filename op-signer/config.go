package app

import (
	"github.com/urfave/cli/v2"

	opservice "github.com/ethereum-optimism/optimism/op-service"
	"github.com/ethereum-optimism/optimism/op-service/log/logcli"
	opmetrics "github.com/ethereum-optimism/optimism/op-service/metrics"
	"github.com/ethereum-optimism/optimism/op-service/oppprof"
	oprpc "github.com/ethereum-optimism/optimism/op-service/rpc"
	optls "github.com/ethereum-optimism/optimism/op-service/tls"

	"github.com/ethereum-optimism/infra/op-signer/provider"
)

const (
	ServiceConfigPathFlagName = "config"
	ClientEndpointFlagName    = "endpoint"
	KMSAttemptTimeoutFlagName = "kms.attempt-timeout"
	KMSMaxAttemptsFlagName    = "kms.max-attempts"
)

func CLIFlags(envPrefix string) []cli.Flag {
	flags := []cli.Flag{
		&cli.StringFlag{
			Name:    ServiceConfigPathFlagName,
			Usage:   "Signer service configuration file path",
			Value:   "config.yaml",
			EnvVars: opservice.PrefixEnvVar(envPrefix, "SERVICE_CONFIG"),
		},
		&cli.DurationFlag{
			Name: KMSAttemptTimeoutFlagName,
			Usage: "Timeout of one KMS signing attempt. For GCP and AWS, one attempt is GetPublicKey plus the sign " +
				"call. When an attempt times out and the client still waits, op-signer starts a new attempt. " +
				"0 disables the timeout and the retries. Otherwise at least 100ms.",
			Value:   0,
			EnvVars: opservice.PrefixEnvVar(envPrefix, "KMS_ATTEMPT_TIMEOUT"),
		},
		&cli.IntFlag{
			Name:    KMSMaxAttemptsFlagName,
			Usage:   "Maximum attempts per KMS call when " + KMSAttemptTimeoutFlagName + " is set (1 to 10)",
			Value:   3,
			EnvVars: opservice.PrefixEnvVar(envPrefix, "KMS_MAX_ATTEMPTS"),
		},
	}
	flags = append(flags, oprpc.CLIFlags(envPrefix)...)
	flags = append(flags, logcli.CLIFlags(envPrefix)...)
	flags = append(flags, opmetrics.CLIFlags(envPrefix)...)
	flags = append(flags, oppprof.CLIFlags(envPrefix)...)
	flags = append(flags, optls.CLIFlags(envPrefix)...)
	return flags
}

type Config struct {
	ClientEndpoint    string
	ServiceConfigPath string
	KMSRetry          provider.RetryConfig

	TLSConfig     optls.CLIConfig
	RPCConfig     oprpc.CLIConfig
	LogConfig     logcli.CLIConfig
	MetricsConfig opmetrics.CLIConfig
	PprofConfig   oppprof.CLIConfig
}

func (c Config) Check() error {
	if err := c.KMSRetry.Check(); err != nil {
		return err
	}
	if err := c.RPCConfig.Check(); err != nil {
		return err
	}
	if err := c.MetricsConfig.Check(); err != nil {
		return err
	}
	if err := c.PprofConfig.Check(); err != nil {
		return err
	}
	if err := c.TLSConfig.Check(); err != nil {
		return err
	}
	return nil
}

func NewConfig(ctx *cli.Context) *Config {
	return &Config{
		ClientEndpoint:    ctx.String(ClientEndpointFlagName),
		ServiceConfigPath: ctx.String(ServiceConfigPathFlagName),
		TLSConfig:         optls.ReadCLIConfigWithPrefix(ctx, ""),
		RPCConfig:         oprpc.ReadCLIConfig(ctx),
		LogConfig:         logcli.ReadCLIConfig(ctx),
		MetricsConfig:     opmetrics.ReadCLIConfig(ctx),
		PprofConfig:       oppprof.ReadCLIConfig(ctx),
		KMSRetry: provider.RetryConfig{
			AttemptTimeout: ctx.Duration(KMSAttemptTimeoutFlagName),
			MaxAttempts:    ctx.Int(KMSMaxAttemptsFlagName),
		},
	}
}
