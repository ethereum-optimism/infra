package app

import (
	"flag"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli/v2"

	"github.com/ethereum-optimism/infra/op-signer/provider"
)

func TestConfig_ReadsKMSRetryFromEnv(t *testing.T) {
	t.Setenv("OP_SIGNER_KMS_ATTEMPT_TIMEOUT", "1s")
	t.Setenv("OP_SIGNER_KMS_MAX_ATTEMPTS", "3")

	flagSet := flag.NewFlagSet("test", flag.ContinueOnError)
	for _, f := range CLIFlags("OP_SIGNER") {
		require.NoError(t, f.Apply(flagSet))
	}
	require.NoError(t, flagSet.Parse(nil))
	cfg := NewConfig(cli.NewContext(cli.NewApp(), flagSet, nil))

	assert.Equal(t, provider.RetryConfig{AttemptTimeout: time.Second, MaxAttempts: 3}, cfg.KMSRetry)
}

func TestConfig_CheckValidatesKMSRetry(t *testing.T) {
	cfg := Config{KMSRetry: provider.RetryConfig{AttemptTimeout: 5 * time.Millisecond, MaxAttempts: 3}}
	assert.ErrorContains(t, cfg.Check(), "KMS attempt timeout")
}
