// The live 499 artifact and its version4 API declaration cross the real
// production successor path only under the already signed successor opt-in.
package validator

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/centrifuge/go-substrate-rpc-client/v4/types"
	"github.com/centrifuge/go-substrate-rpc-client/v4/types/codec"
	"github.com/urfoundation/sn/crv4"
)

const productionSuccessorTest499Code = "0x394fd5613fb6a726d1c9814e71db722921d5ecffc91bc815a0e8cfbf28a5789c"
const productionSuccessorTest499Metadata = "0xd1b08ab87bedcdc2e7a17eb582b245db9bc646e9f3f766d8cec9363010e1d23d"

// Finney's state_getRuntimeVersion at block 9679903, the first block whose
// state runs subtensor v499.
const productionSuccessorTest499VersionReply = `{"specName":"node-subtensor","implName":"node-subtensor","authoringVersion":1,"specVersion":499,"implVersion":1,"apis":[["0xdf6acb689907609b",5],["0x37e397fc7c91f5e4",2],["0x40fe3ad401f8959a",6],["0xfbc577b9d747efd6",1],["0xd2bc9897eed08f15",3],["0xf78b278be53f454c",2],["0xdd718d5cc53262d4",1],["0xab3c0572291feb8b",1],["0xed99c5acb25eedf5",3],["0xbc9d89904f5b923f",1],["0x37c8bb1350a9a2a8",4],["0xf3ff14d5ab527059",3],["0x582211f65bb14b89",6],["0xe65b00e46cedd0aa",2],["0x68b66ba122c93fa7",2],["0x42e62be4a39e5b60",1],["0x806df4ccaa9ed485",1],["0x8375104b299b74c5",4],["0x5d1fbfbe852f2807",1],["0xc6886e2f8e598b0a",2],["0x43580abff6baab45",5],["0x292808ec5d0c890b",3],["0xc0de4984d112f3b4",1],["0xcbca25e39f142387",2],["0xa8b093e6508d9e9c",1],["0x1c4585bd5c707202",1]],"transactionVersion":2,"systemVersion":1,"stateVersion":1}`

func newProductionSuccessor499TestFixture(t *testing.T, optIn bool) *productionSuccessorTestFixture {
	t.Helper()
	fixture := newProductionSuccessorTestFixture(t, optIn)
	_, wire := provisionalValidatorMetadataTest(t, "../crv4/testdata/runtime499-metadata.scale.gz.base64", productionSuccessorTest499Metadata)
	fixture.successorWire, fixture.successorCode = wire, productionSuccessorTest499Code
	if err := json.Unmarshal([]byte(productionSuccessorTest499VersionReply), &fixture.successorVersion); err != nil {
		t.Fatal(err)
	}
	return fixture
}

// The signing gate that authenticates the native runtime at a block the new
// runtime produced, which is what halted production before this review.
func TestProductionRuntimeSuccessorCrossesRuntime499(t *testing.T) {
	fixture := newProductionSuccessor499TestFixture(t, true)
	native, cfg := fixture.rpc.native, fixture.cfg
	approved := releaseNativeRuntimeIdentity(cfg)
	if err := enableReleaseRuntimeSuccession(native, cfg); err != nil {
		t.Fatal(err)
	}
	if err := authenticatePinnedNativeRuntimeAtContext(t.Context(), native, cfg, mainnetRuntimeTestBlock(150)); err != nil {
		t.Fatal(err)
	}
	if err := authenticatePinnedNativeRuntimeAtContext(t.Context(), native, cfg, mainnetRuntimeTestBlock(170)); err != nil {
		t.Fatalf("compatible runtime499 API4 successor halted production: %v", err)
	}
	if uint32(native.Runtime.SpecVersion) != 499 || uint32(native.Runtime.TransactionVersion) != 2 || validateReleaseNativeSigningRuntime(native, cfg) != nil {
		t.Fatal("signing view did not bind the exact runtime499 successor at transaction version 2")
	}
	if native.ValidateValidatorProducerRuntime(approved) == nil {
		t.Fatal("runtime499 successor satisfied the unchanged approved anchor itself")
	}
	historical := *native
	if err := authenticateHistoricalNativeRuntimeAtContext(t.Context(), &historical, cfg, mainnetRuntimeTestBlock(150)); err != nil || uint32(historical.Runtime.SpecVersion) != 473 {
		t.Fatal("runtime499 admission changed the exact historical opening", err)
	}
	if validateReleaseNativeSigningRuntime(&historical, cfg) == nil {
		t.Fatal("historical predecessor view acquired current signing authority")
	}
	if err := validatePreparedNativeRuntimeContext(t.Context(), native, cfg, mainnetRuntimeTestBlock(150), mainnetRuntimeTestBlock(170)); err == nil {
		t.Fatal("runtime499 replayed bytes prepared under its predecessor")
	}
}

// What the review did not admit is still refused, and the refusal keeps the
// text operators and the docs rely on: the signed opt-in, the next spec,
// another transaction or state version, 499 at the earlier API declaration,
// 497 at version4.
func TestProductionRuntime499RetainsAuthorityAndInterfaceRefusals(t *testing.T) {
	for _, fault := range []string{"no-opt-in", "next-spec", "transaction-version", "state-version", "api3", "runtime497-api4", "changed-interface"} {
		t.Run(fault, func(t *testing.T) {
			fixture := newProductionSuccessor499TestFixture(t, fault != "no-opt-in")
			native, cfg := fixture.rpc.native, fixture.cfg
			if err := enableReleaseRuntimeSuccession(native, cfg); err != nil {
				t.Fatal(err)
			}
			if err := authenticatePinnedNativeRuntimeAtContext(t.Context(), native, cfg, mainnetRuntimeTestBlock(150)); err != nil {
				t.Fatal(err)
			}
			want := ""
			switch fault {
			case "next-spec":
				fixture.successorVersion["specVersion"], want = 500, "not a successor"
			case "transaction-version":
				fixture.successorVersion["transactionVersion"], want = 3, "not a successor"
			case "state-version":
				fixture.successorVersion["stateVersion"], fixture.successorVersion["systemVersion"], want = 2, 2, "not a successor"
			case "api3":
				for _, raw := range fixture.successorVersion["apis"].([]any) {
					if pair := raw.([]any); pair[0] == "0x8375104b299b74c5" {
						pair[1] = float64(3)
					}
				}
				want = "SubnetInfoRuntimeApi version3 requires the reviewed"
			case "runtime497-api4":
				fixture.successorVersion["specVersion"], want = 497, "SubnetInfoRuntimeApi version4 requires the reviewed node-subtensor/498/2/1 or node-subtensor/499/2/1 or node-subtensor/500/3/1 or node-subtensor/501/3/1 or node-subtensor/502/3/1 or node-subtensor/503/3/1 or node-subtensor/504/3/1 or node-subtensor/505/3/1 or node-subtensor/506/3/1 or node-subtensor/507/3/1 tuple"
			case "changed-interface":
				metadata, _ := provisionalValidatorMetadataTest(t, "../crv4/testdata/runtime499-metadata.scale.gz.base64", productionSuccessorTest499Metadata)
				changed := false
				for index := range metadata.AsMetadataV14.Pallets {
					pallet := &metadata.AsMetadataV14.Pallets[index]
					if pallet.Name != crv4.PalletName {
						continue
					}
					for item := range pallet.Storage.Items {
						if string(pallet.Storage.Items[item].Name) == "SubnetEpochIndex" {
							pallet.Storage.Items[item].Type.AsMap.Hashers = []types.StorageHasherV10{{IsTwox64Concat: true}}
							changed = true
						}
					}
				}
				if !changed {
					t.Fatal("changed-interface fixture did not locate its target")
				}
				encoded, err := codec.EncodeToHex(metadata)
				if err != nil {
					t.Fatal(err)
				}
				fixture.successorWire, want = encoded, "SubnetEpochIndex changed"
			}
			err := authenticatePinnedNativeRuntimeAtContext(t.Context(), native, cfg, mainnetRuntimeTestBlock(170))
			if err == nil || want != "" && !strings.Contains(err.Error(), want) {
				t.Fatalf("%s was not refused with %q: %v", fault, want, err)
			}
			if validateReleaseNativeSigningRuntime(native, cfg) != nil {
				t.Fatalf("%s refusal changed the retained approved signing view", fault)
			}
		})
	}
}
