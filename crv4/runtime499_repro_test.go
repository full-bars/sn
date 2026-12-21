// Runtime 499 metadata and its version4 API declaration are public protocol
// evidence, not artifact authority.
package crv4

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/centrifuge/go-substrate-rpc-client/v4/types"
)

const runtime499TestMetadataSizeForkRepro = 413082
const runtime499TestMetadataSha256ForkRepro = "53a8711bef00dc0def175e936b1d75b6f6c17d33dfa15b454d24a0ac75598b22"
const runtime499TestMetadataHashForkRepro = "0xd1b08ab87bedcdc2e7a17eb582b245db9bc646e9f3f766d8cec9363010e1d23d"

// The state_getStorageHash of :code once that Wasm (subtensor v499, 3efc1d78)
// runs: its BLAKE2b-256, which the release's srtool digest also records.
const runtime499TestCodeHashForkRepro = "0x394fd5613fb6a726d1c9814e71db722921d5ecffc91bc815a0e8cfbf28a5789c"

// Finney's full declaration at block 9679903, the first block whose state runs
// subtensor v499.
const runtime499TestVersionReplyForkRepro = `{"specName":"node-subtensor","implName":"node-subtensor","authoringVersion":1,"specVersion":499,"implVersion":1,"apis":[["0xdf6acb689907609b",5],["0x37e397fc7c91f5e4",2],["0x40fe3ad401f8959a",6],["0xfbc577b9d747efd6",1],["0xd2bc9897eed08f15",3],["0xf78b278be53f454c",2],["0xdd718d5cc53262d4",1],["0xab3c0572291feb8b",1],["0xed99c5acb25eedf5",3],["0xbc9d89904f5b923f",1],["0x37c8bb1350a9a2a8",4],["0xf3ff14d5ab527059",3],["0x582211f65bb14b89",6],["0xe65b00e46cedd0aa",2],["0x68b66ba122c93fa7",2],["0x42e62be4a39e5b60",1],["0x806df4ccaa9ed485",1],["0x8375104b299b74c5",4],["0x5d1fbfbe852f2807",1],["0xc6886e2f8e598b0a",2],["0x43580abff6baab45",5],["0x292808ec5d0c890b",3],["0xc0de4984d112f3b4",1],["0xcbca25e39f142387",2],["0xa8b093e6508d9e9c",1],["0x1c4585bd5c707202",1]],"transactionVersion":2,"systemVersion":1,"stateVersion":1}`

var runtime499TestIdentityForkRepro = RuntimeVersionIdentity{SpecName: "node-subtensor", SpecVersion: 499, TransactionVersion: 2, StateVersion: 1}

// One bounded gzip member must match both independent content digests.
func runtime499TestMetadataBytesForkRepro(t *testing.T) []byte {
	t.Helper()
	encoded, err := os.ReadFile("testdata/runtime499-metadata.scale.gz.base64")
	if err != nil {
		t.Fatal(err)
	}
	compressed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(encoded)))
	if err != nil {
		t.Fatal(err)
	}
	input := bytes.NewReader(compressed)
	reader, err := gzip.NewReader(input)
	if err != nil {
		t.Fatal(err)
	}
	reader.Multistream(false)
	raw, readErr := io.ReadAll(io.LimitReader(reader, runtime499TestMetadataSizeForkRepro+1))
	closeErr := reader.Close()
	if readErr != nil || closeErr != nil || len(raw) != runtime499TestMetadataSizeForkRepro || input.Len() != 0 {
		t.Fatalf("bounded runtime499 metadata member differs: read=%v close=%v bytes=%d trailing=%d", readErr, closeErr, len(raw), input.Len())
	}
	if digest := sha256.Sum256(raw); hex.EncodeToString(digest[:]) != runtime499TestMetadataSha256ForkRepro {
		t.Fatal("runtime499 fixture SHA256 differs")
	}
	return raw
}

func runtime499TestMetadataForkRepro(t *testing.T) *types.Metadata {
	t.Helper()
	metadata, hash, err := DecodeRuntimeMetadata(fmt.Sprintf("0x%x", runtime499TestMetadataBytesForkRepro(t)))
	if err != nil || hash != runtime499TestMetadataHashForkRepro {
		t.Fatalf("runtime499 normal metadata decoder/pin: %v %s", err, hash)
	}
	return metadata
}

func TestRuntime499FleetMetadata(t *testing.T) {
	metadata := runtime499TestMetadataForkRepro(t)
	for _, purpose := range []FleetRuntimePurpose{FleetRegistrationRead, FleetRegistrationWrite, FleetCommitmentRead, FleetCommitmentWrite, FleetDispatchRead, FleetFrontierRead, FleetFrontierWrite} {
		t.Run(string(purpose), func(t *testing.T) {
			if err := ValidateFleetRuntimeMetadata(metadata, purpose); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The consumed selective-metagraph declaration is version4, which only runtime
// 498 and 499 carry: 499 at any other version, and 497 at version4, stay out.
func TestRuntime499ProducerApiDeclaration(t *testing.T) {
	if err := validateValidatorProducerRuntimeApis(json.RawMessage(runtime499TestVersionReplyForkRepro)); err != nil {
		t.Fatalf("runtime499 consumed API declaration refused: %v", err)
	}
	for _, test := range []struct {
		name    string
		version int
		reply   string
		want    string
	}{
		{name: "runtime499 version6", version: 6, reply: runtime499TestVersionReplyForkRepro, want: "consumed SubnetInfoRuntimeApi is not version2"},
		{name: "runtime499 version5", version: 5, reply: runtime499TestVersionReplyForkRepro, want: "SubnetInfoRuntimeApi version5 requires the reviewed"},
		{name: "runtime499 version3", version: 3, reply: runtime499TestVersionReplyForkRepro, want: "SubnetInfoRuntimeApi version3 requires the reviewed"},
		{name: "runtime499 version2", version: 2, reply: runtime499TestVersionReplyForkRepro, want: "version2 is not carried by runtime498 or runtime499"},
	} {
		if err := validateValidatorProducerRuntimeApis(runtime499TestDeclaration(t, test.reply, test.version)); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("%s refusal %v does not carry %q", test.name, err, test.want)
		}
	}
	claiming497 := strings.Replace(runtime499TestVersionReplyForkRepro, `"specVersion":499`, `"specVersion":497`, 1)
	if err := validateValidatorProducerRuntimeApis(json.RawMessage(claiming497)); err == nil ||
		!strings.Contains(err.Error(), "SubnetInfoRuntimeApi version4 requires the reviewed node-subtensor/498/2/1") {
		t.Fatalf("runtime497 at version4 refusal: %v", err)
	}
}

// Rewrites the consumed declaration's version and keeps the rest of the reply.
func runtime499TestDeclaration(t *testing.T, reply string, version int) json.RawMessage {
	t.Helper()
	var value map[string]any
	if err := json.Unmarshal([]byte(reply), &value); err != nil {
		t.Fatal(err)
	}
	for _, raw := range value["apis"].([]any) {
		if pair := raw.([]any); pair[0] == "0x8375104b299b74c5" {
			pair[1] = float64(version)
		}
	}
	raw, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// A raised transaction version is signed data: it joins the producer encoding
// family only as an exact reviewed identity.
func TestRuntime499RaisedTransactionVersion(t *testing.T) {
	for _, version := range []RuntimeVersionIdentity{
		{SpecName: "node-subtensor", SpecVersion: 494, TransactionVersion: 2, StateVersion: 1},
		{SpecName: "node-subtensor", SpecVersion: 495, TransactionVersion: 2, StateVersion: 1},
		{SpecName: "node-subtensor", SpecVersion: 497, TransactionVersion: 2, StateVersion: 1},
		{SpecName: "node-subtensor", SpecVersion: 498, TransactionVersion: 2, StateVersion: 1},
		runtime499TestIdentityForkRepro,
	} {
		if !reviewedRaisedTransactionVersion(version) {
			t.Fatalf("reviewed identity %s/ is outside the raised family", describeRuntimeVersion(version))
		}
	}
	for _, version := range []RuntimeVersionIdentity{
		{SpecName: "node-subtensor", SpecVersion: 499, TransactionVersion: 1, StateVersion: 1},
		{SpecName: "node-subtensor", SpecVersion: 499, TransactionVersion: 3, StateVersion: 1},
		{SpecName: "node-subtensor", SpecVersion: 500, TransactionVersion: 2, StateVersion: 1},
		{SpecName: "node-subtensor", SpecVersion: 496, TransactionVersion: 2, StateVersion: 1},
		{SpecName: "other", SpecVersion: 499, TransactionVersion: 2, StateVersion: 1},
		{SpecName: "node-subtensor", SpecVersion: 499, TransactionVersion: 2, StateVersion: 2},
	} {
		if reviewedRaisedTransactionVersion(version) {
			t.Fatalf("unreviewed identity %s/ joined the raised family", describeRuntimeVersion(version))
		}
	}
}

// The code hash and tuple named by the reviewed authority document are the ones
// this package authenticates for runtime 499.
func TestRuntime499AuthorityCoordinates(t *testing.T) {
	identity, err := canonicalRuntimeArtifactIdentity(RuntimeArtifactIdentity{Version: runtime499TestIdentityForkRepro, CodeHash: runtime499TestCodeHashForkRepro, MetadataHash: runtime499TestMetadataHashForkRepro})
	if err != nil {
		t.Fatal(err)
	}
	if identity.Version != runtime499TestIdentityForkRepro || identity.CodeHash != runtime499TestCodeHashForkRepro || identity.MetadataHash != runtime499TestMetadataHashForkRepro {
		t.Fatalf("runtime499 authority coordinates changed: %+v", identity)
	}
}
