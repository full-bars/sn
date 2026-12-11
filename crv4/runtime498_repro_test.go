// Runtime 498 metadata is public protocol evidence, not artifact authority.
package crv4

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"github.com/centrifuge/go-substrate-rpc-client/v4/types"
	"io"
	"os"
	"testing"
)

const runtime498TestMetadataSizeForkRepro = 412195
const runtime498TestMetadataSha256ForkRepro = "119aa43beb044dd758daf0630d8d301ab266170b2ae3d558b46f24e2cb16c8c6"
const runtime498TestMetadataHashForkRepro = "0xe3648787aefc118777ec623e31f42709a28eb9542d839026042f93067bab23eb"

// The state_getStorageHash of :code once that Wasm (SHA-256 7521dae3) runs: its
// BLAKE2b-256, which the release's srtool digest also records.
const runtime498TestCodeHashForkRepro = "0x40d46b2ecf0242659b043822302ba9a9932ef7839bf65ef349706747c911121d"

var runtime498TestIdentityForkRepro = RuntimeVersionIdentity{SpecName: "node-subtensor", SpecVersion: 498, TransactionVersion: 2, StateVersion: 1}

// One bounded gzip member must match both independent content digests.
func runtime498TestMetadataBytesForkRepro(t *testing.T) []byte {
	t.Helper()
	compressed, err := os.ReadFile("testdata/runtime498-metadata.scale.gz")
	if err != nil {
		t.Fatal(err)
	}
	input := bytes.NewReader(compressed)
	reader, err := gzip.NewReader(input)
	if err != nil {
		t.Fatal(err)
	}
	reader.Multistream(false)
	raw, readErr := io.ReadAll(io.LimitReader(reader, runtime498TestMetadataSizeForkRepro+1))
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil || len(raw) != runtime498TestMetadataSizeForkRepro || input.Len() != 0 {
		t.Fatalf("bounded runtime498 metadata member differs: read=%v close=%v bytes=%d trailing=%d", readErr, closeErr, len(raw), input.Len())
	}
	if digest := sha256.Sum256(raw); hex.EncodeToString(digest[:]) != runtime498TestMetadataSha256ForkRepro {
		t.Fatal("runtime498 fixture SHA256 differs")
	}
	return raw
}

func runtime498TestMetadataForkRepro(t *testing.T) *types.Metadata {
	t.Helper()
	metadata, hash, err := DecodeRuntimeMetadata(fmt.Sprintf("0x%x", runtime498TestMetadataBytesForkRepro(t)))
	if err != nil || hash != runtime498TestMetadataHashForkRepro {
		t.Fatalf("runtime498 normal metadata decoder/pin: %v %s", err, hash)
	}
	return metadata
}

func TestRuntime498FleetMetadata(t *testing.T) {
	metadata := runtime498TestMetadataForkRepro(t)
	for _, purpose := range []FleetRuntimePurpose{FleetRegistrationRead, FleetRegistrationWrite, FleetCommitmentRead, FleetCommitmentWrite, FleetDispatchRead, FleetFrontierRead, FleetFrontierWrite} {
		t.Run(string(purpose), func(t *testing.T) {
			if err := ValidateFleetRuntimeMetadata(metadata, purpose); err != nil {
				t.Fatal(err)
			}
		})
	}
}
