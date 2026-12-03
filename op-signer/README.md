# @eth-optimism/signer

Signer service and client library

## Setup

Install go1.21

```shell
make build

# if not using direnv
source .envrc
./bin/signer
```

## Configuration

`op-signer` uses a `config.yaml` file to configure KMS providers and clients:

```yaml
# the KMS provider to use, must be one of: GCP (default), AWS, LOCAL
provider: GCP
# a list of client auth configurations
auth:
    # DNS name of the client connecting to op-signer
    # Must match the DNS name in the TLS certificate
  - name: localhost
    # key locator for the KMS provider
    key: projects/my-gcp-project/locations/my-region/keyRings/my-ring/cryptoKeys/my-key/cryptoKeyVersions/1
    # chain ID the signer can sign transactions for [optional]
    chainID: 00000000
    # sender address that is sending the RPC request [optional]
    fromAddress: 0x0000000000000000000000000000000000000000
    # restrict this client/key to opsigner_signMessage; requires fromAddress [optional, default false]
    messageSigningOnly: false
    # addresses the sender is authorized to send transactions to [optional]
    toAddresses:
      - 0x0000000000000000000000000000000000000000
    # hex-encoded maximum transaction value [optional]
    maxValue: "0x0"
```

### KMS Providers

`op-signer` supports multiple KMS providers:

- `GCP`: Google Cloud Platform's Key Management Service
  > GCP credentials must be provided
- `AWS`: Amazon Web Service's Key Management Service
  > AWS credentials must be provided
- `LOCAL`: local private key files

#### Local Provider

> ⚠️ DO NOT USE THE LOCAL PROVIDER IN PRODUCTION ENVIRONMENTS ⚠️

When using `op-signer` with the `LOCAL` KMS provider you must specify a path to a private key file in each `auth[].key` field.

The provider expects:

- `PEM`-formatted private key files
- containing a key in `SEC1` format
- using the `secp256k1` elliptic curve
- with explicitly encoded curve parameters.

You can use the following command to generate such a key:

```shell
openssl ecparam -name secp256k1 -genkey -noout -param_enc explicit -out "ec_private.pem"
```

### KMS per-attempt timeout

A single KMS call can stall on one slow KMS backend while other calls stay fast. By default `op-signer` sets no timeout of its own. A stalled call then holds the request until the client gives up, or until the server's write timeout (about 30 s) or the KMS client's default timeout (60 s for GCP).

Set `--kms.attempt-timeout` (`OP_SIGNER_KMS_ATTEMPT_TIMEOUT`) to give each signing attempt its own timeout. When an attempt times out and the client still waits, `op-signer` starts a new attempt, up to `--kms.max-attempts` (`OP_SIGNER_KMS_MAX_ATTEMPTS`, default 3). Errors that the KMS client returns are not retried by `op-signer`.

- The default is `0`, which keeps the old behavior. Otherwise the timeout must be at least `100ms`, and the attempts must be 1 to 10.
- For GCP and AWS, one attempt is two KMS calls in a row: `GetPublicKey`, then the sign call. Choose the timeout for both together.
- The KMS client retries some fast errors itself (for example `Unavailable`, or AWS throttling) inside an attempt. If those retries use up the attempt time, the attempt counts as a timeout and is retried.
- Keep `attempt-timeout × max-attempts` below the client's request timeout. For block signing, the client cancels at 5 s, so `1s` with 3 attempts fits.
- Choose a timeout well above the normal KMS latency of the key, or normal calls are cancelled and retried.
- In a broad KMS slowdown, each signature can make up to `max-attempts` times the KMS calls. The setting is meant for latency-sensitive signers, such as block signers.
- The `LOCAL` provider ignores the context, so the setting has no effect there.

Metrics:

- `signer_kms_attempt_timeouts_total{result}` counts attempts that timed out. `result="retried"` means a new attempt started, `result="exhausted"` means it was the last attempt.
- `signer_kms_calls_with_timeout_total{outcome}` counts signing calls that had at least one timed-out attempt. `outcome` is `succeeded`, `failed`, or `caller_ended` (the client cancelled or its deadline ended).

## Message signing

The `opsigner_signMessage` JSON-RPC method signs arbitrary messages for clients configured with
`messageSigningOnly: true`. The request supplies the raw message bytes and expected sender address:

```json
{
  "jsonrpc": "2.0",
  "method": "opsigner_signMessage",
  "params": [{
    "message": "0x68656c6c6f",
    "senderAddress": "0x0000000000000000000000000000000000000000"
  }],
  "id": 1
}
```

The server authorizes both the client certificate DNS name and `senderAddress`, computes the
EIP-191 message hash, and returns a 65-byte signature. Clients must send the original message, not
a precomputed digest.

A client name may have both message-signing-only entries and regular entries, in any order.
Message signing only considers `messageSigningOnly` entries, while transaction and block payload
signing skip them.

## Testing with local TLS

An mTLS connection is required between `op-signer` and the requesting service.

To test services in your local environment:

1. run `./gen-local-creds.sh [all|ca|client|client_tls|client_key] [clients]`
2. Check that `/tls` folder has been created with certificates and keys
2. Set the appropriate flags (`tls.cert`, `tls.key`, `tls.ca`) to the corresponding files under `/tls/<client>`
