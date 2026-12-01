package api

import (
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"testing"

	v1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/dappnode/mev-sp-oracle/config"
	"github.com/dappnode/mev-sp-oracle/contract"
	"github.com/dappnode/mev-sp-oracle/oracle"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
)

func Test_ApplyNonFinalizedState_Subscription(t *testing.T) {

	api := NewApiService(&oracle.Config{
		CollateralInWei: big.NewInt(1000),
	}, &config.CliConfig{ApiPort: 7300}, nil, nil)

	type test struct {
		Collateral          *big.Int
		OracleState         oracle.ValidatorStatus
		UpdatedState        oracle.ValidatorStatus
		EvenValidatorIndex  uint64
		BeaconState         v1.ValidatorState
		ValidatorWithdrawal []byte
		EventSender         common.Address
		BeforePending       *big.Int
		AfterPending        *big.Int
	}

	testVector := []test{
		// Valid subscription
		{big.NewInt(1000), oracle.Untracked, oracle.Active, 1, v1.ValidatorStateActiveOngoing, []byte{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, common.Address{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, big.NewInt(0), big.NewInt(1000)},

		// Valid subscription with prev balance
		{big.NewInt(1000), oracle.Untracked, oracle.Active, 1, v1.ValidatorStateActiveOngoing, []byte{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, common.Address{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, big.NewInt(93565432), big.NewInt(93565432 + 1000)},

		// More collateral than needed
		{big.NewInt(9999999), oracle.Untracked, oracle.Active, 1, v1.ValidatorStateActiveOngoing, []byte{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, common.Address{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, big.NewInt(0), big.NewInt(9999999)},

		// Not enough collateral
		{big.NewInt(1), oracle.Untracked, oracle.Untracked, 1, v1.ValidatorStateActiveOngoing, []byte{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, common.Address{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, big.NewInt(0), big.NewInt(0)},

		// Already subscribed
		{big.NewInt(1000), oracle.Active, oracle.Active, 1, v1.ValidatorStateActiveOngoing, []byte{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, common.Address{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, big.NewInt(0), big.NewInt(0)},

		// Yellow card subscribes again
		{big.NewInt(1000), oracle.YellowCard, oracle.YellowCard, 1, v1.ValidatorStateActiveOngoing, []byte{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, common.Address{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, big.NewInt(0), big.NewInt(0)},

		// Banned subscribes
		{big.NewInt(1000), oracle.Banned, oracle.Banned, 1, v1.ValidatorStateActiveOngoing, []byte{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, common.Address{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, big.NewInt(0), big.NewInt(0)},

		// Unsubscribed subscribes again
		{big.NewInt(1000), oracle.NotSubscribed, oracle.Active, 1, v1.ValidatorStateActiveOngoing, []byte{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, common.Address{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, big.NewInt(0), big.NewInt(1000)},

		// Slashed tries to subcribe
		{big.NewInt(1000), oracle.NotSubscribed, oracle.NotSubscribed, 1, v1.ValidatorStateExitedSlashed, []byte{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, common.Address{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, big.NewInt(0), big.NewInt(0)},

		// Sender is not withdrwal address
		{big.NewInt(1000), oracle.NotSubscribed, oracle.NotSubscribed, 1, v1.ValidatorStateExitedSlashed, []byte{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, common.Address{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, big.NewInt(0), big.NewInt(0)},

		// Subscription sent for another validator index
		{big.NewInt(1000), oracle.Untracked, oracle.Untracked, 99, v1.ValidatorStateActiveOngoing, []byte{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, common.Address{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, big.NewInt(0), big.NewInt(0)},
	}

	for _, test := range testVector {
		subs := []Subscription{
			{
				Event: &contract.ContractSubscribeValidator{
					ValidatorID:            test.EvenValidatorIndex,
					SubscriptionCollateral: test.Collateral,
					Sender:                 test.EventSender,
					Raw:                    types.Log{BlockNumber: 1},
				},
				Validator: &v1.Validator{
					Index:  1,
					Status: test.BeaconState,
					Validator: &phase0.Validator{
						WithdrawalCredentials: test.ValidatorWithdrawal,
					},
				},
			},
		}
		validators := map[uint64]*oracle.ValidatorInfo{
			1: {
				ValidatorStatus:   test.OracleState,
				WithdrawalAddress: hexutil.Encode(test.ValidatorWithdrawal[:]),
				ValidatorIndex:    test.EvenValidatorIndex,
				PendingRewardsWei: test.BeforePending,
			},
		}
		api.ApplyNonFinalizedState(subs, []Unsubscription{}, validators)
		require.Equal(t, test.UpdatedState, validators[1].ValidatorStatus)
		require.Equal(t, test.AfterPending, validators[1].PendingRewardsWei)
		require.Equal(t, "0x9427a30991170f917d7b83def6e44d26577871ed", validators[1].WithdrawalAddress)
	}
}

func Test_ApplyNonFinalizedState_Unsubscribe(t *testing.T) {
	api := NewApiService(&oracle.Config{
		CollateralInWei: big.NewInt(1000),
	}, &config.CliConfig{ApiPort: 7300}, nil, nil)

	type test struct {
		OracleState         oracle.ValidatorStatus
		UpdatedState        oracle.ValidatorStatus
		EventValidatorIndex uint64
		EventSender         common.Address
		BeforePending       *big.Int
		AfterPending        *big.Int
	}

	testVector := []test{
		// Valid unsubscription
		{oracle.Active, oracle.NotSubscribed, 500, common.Address{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, big.NewInt(900000), big.NewInt(0)},

		// Unsubscription sent for another validator index
		{oracle.Active, oracle.Active, 1, common.Address{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237}, big.NewInt(50000), big.NewInt(50000)},

		// Unsubscription sent from a wrong with address
		{oracle.Active, oracle.Active, 500, common.Address{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}, big.NewInt(676543), big.NewInt(676543)},
	}

	for _, test := range testVector {
		validators := map[uint64]*oracle.ValidatorInfo{
			500: {
				ValidatorStatus:   test.OracleState,
				WithdrawalAddress: "0x9427a30991170f917d7b83def6e44d26577871ed",
				ValidatorIndex:    500,
				PendingRewardsWei: test.BeforePending,
			},
		}

		unsubs := []Unsubscription{
			{
				Event: &contract.ContractUnsubscribeValidator{
					ValidatorID: test.EventValidatorIndex,
					Sender:      test.EventSender,
					Raw:         types.Log{BlockNumber: 1},
				},
				Validator: &v1.Validator{
					Index: 500,
					Validator: &phase0.Validator{
						WithdrawalCredentials: []byte{148, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237},
					},
				},
			},
		}
		api.ApplyNonFinalizedState([]Subscription{}, unsubs, validators)
		require.Equal(t, test.UpdatedState, validators[500].ValidatorStatus)
		require.Equal(t, test.AfterPending, validators[500].PendingRewardsWei)
	}

}

func Test_ApplyNonFinalizedState_MultipleEvents(t *testing.T) {
	api := NewApiService(&oracle.Config{
		CollateralInWei: big.NewInt(1000),
	}, &config.CliConfig{ApiPort: 7300}, nil, nil)

	validators := map[uint64]*oracle.ValidatorInfo{
		1: {
			ValidatorStatus:   oracle.NotSubscribed,
			WithdrawalAddress: "0x0127a30991170f917d7b83def6e44d26577871ed",
			ValidatorIndex:    1,
			PendingRewardsWei: big.NewInt(0),
		},
		2: {
			ValidatorStatus:   oracle.Untracked,
			WithdrawalAddress: "0x0227a30991170f917d7b83def6e44d26577871ed",
			ValidatorIndex:    2,
			PendingRewardsWei: big.NewInt(0),
		},
		3: {
			ValidatorStatus:   oracle.Untracked,
			WithdrawalAddress: "0x0327a30991170f917d7b83def6e44d26577871ed",
			ValidatorIndex:    3,
			PendingRewardsWei: big.NewInt(0),
		},
	}

	// Apply multiple events to the validator in blocks

	// Subscriptions in block 1000, 2000 and 3000. Unordered
	subs := []Subscription{
		{
			// Subscribe validator 3
			Event: &contract.ContractSubscribeValidator{
				ValidatorID:            3,
				SubscriptionCollateral: big.NewInt(1000),
				Sender:                 common.Address{3, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237},
				Raw:                    types.Log{BlockNumber: 5000},
			},
			Validator: &v1.Validator{
				Index:  3,
				Status: v1.ValidatorStateActiveOngoing,
				Validator: &phase0.Validator{
					WithdrawalCredentials: []byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 3, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237},
				},
			},
		},

		{
			// Subscribe validator 1
			Event: &contract.ContractSubscribeValidator{
				ValidatorID:            1,
				SubscriptionCollateral: big.NewInt(1000),
				Sender:                 common.Address{1, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237},
				Raw:                    types.Log{BlockNumber: 1000},
			},
			Validator: &v1.Validator{
				Index:  1,
				Status: v1.ValidatorStateActiveOngoing,
				Validator: &phase0.Validator{
					WithdrawalCredentials: []byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237},
				},
			},
		},

		{
			// Subscribe validator 2
			Event: &contract.ContractSubscribeValidator{
				ValidatorID:            2,
				SubscriptionCollateral: big.NewInt(1000),
				Sender:                 common.Address{2, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237},
				Raw:                    types.Log{BlockNumber: 3000},
			},
			Validator: &v1.Validator{
				Index:  2,
				Status: v1.ValidatorStateActiveOngoing,
				Validator: &phase0.Validator{
					WithdrawalCredentials: []byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237},
				},
			},
		},
	}
	unsubs := []Unsubscription{
		{
			// Unsubscribe validator 2
			Event: &contract.ContractUnsubscribeValidator{
				ValidatorID: 2,
				Sender:      common.Address{2, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237},
				Raw:         types.Log{BlockNumber: 3000},
			},
			Validator: &v1.Validator{
				Index:  2,
				Status: v1.ValidatorStateActiveOngoing,
				Validator: &phase0.Validator{
					WithdrawalCredentials: []byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 2, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237},
				},
			},
		},
	}

	api.ApplyNonFinalizedState(subs, unsubs, validators)
	require.Equal(t, oracle.Active, validators[1].ValidatorStatus)
	require.Equal(t, oracle.NotSubscribed, validators[2].ValidatorStatus)
	require.Equal(t, oracle.Active, validators[3].ValidatorStatus)

	// Unsubscribe val 1 and 3, same block
	unsubs = []Unsubscription{
		{
			Event: &contract.ContractUnsubscribeValidator{
				ValidatorID: 1,
				Sender:      common.Address{1, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237},
				Raw:         types.Log{BlockNumber: 99999},
			},
			Validator: &v1.Validator{
				Index:  1,
				Status: v1.ValidatorStateActiveOngoing,
				Validator: &phase0.Validator{
					WithdrawalCredentials: []byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237},
				},
			},
		},
		{
			Event: &contract.ContractUnsubscribeValidator{
				ValidatorID: 3,
				Sender:      common.Address{3, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237},
				Raw:         types.Log{BlockNumber: 99999},
			},
			Validator: &v1.Validator{
				Index:  3,
				Status: v1.ValidatorStateActiveOngoing,
				Validator: &phase0.Validator{
					WithdrawalCredentials: []byte{1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 3, 39, 163, 9, 145, 23, 15, 145, 125, 123, 131, 222, 246, 228, 77, 38, 87, 120, 113, 237},
				},
			},
		},
	}

	api.ApplyNonFinalizedState([]Subscription{}, unsubs, validators)
	require.Equal(t, oracle.NotSubscribed, validators[1].ValidatorStatus)
	require.Equal(t, oracle.NotSubscribed, validators[2].ValidatorStatus)
	require.Equal(t, oracle.NotSubscribed, validators[3].ValidatorStatus)
}

// Can be used to test the API endpoints, mocking the endpoint
func Test_ApiEndpoint(t *testing.T) {
	/*
		r, _ := http.NewRequest("GET", "/test/abcd", nil)
		w := httptest.NewRecorder()
		vars := map[string]string{
			"mystring": "abcd",
		}
		api := NewApiService(nil, nil, nil)
		r = mux.SetURLVars(r, vars)
		api.handleMemoryValidatorsByWithdrawal(w, r)
		require.Equal(t, 1, 1)
	*/
}

func Test_SyncDistance(t *testing.T) {
	inSync, distance := syncDistance(1000, 1000)
	require.True(t, inSync)
	require.Zero(t, distance)

	inSync, distance = syncDistance(1000, 960)
	require.False(t, inSync)
	require.Equal(t, uint64(40), distance)
}

// From Gloas on, an oracle that processed every settled slot is in sync even if
// it trails finality, and its distance is counted from the latest settled slot
func Test_SyncDistance_FromGloas(t *testing.T) {
	forkSlot := oracle.GloasForkSlot[oracle.HoodiChainId]
	finalized := forkSlot + 64
	latestSettled := oracle.LatestSettledSlot(oracle.HoodiChainId, finalized)
	require.Equal(t, finalized-33, latestSettled)

	inSync, distance := syncDistance(latestSettled, latestSettled)
	require.True(t, inSync)
	require.Zero(t, distance)

	inSync, distance = syncDistance(latestSettled, latestSettled-10)
	require.False(t, inSync)
	require.Equal(t, uint64(10), distance)

	// Before the fork nothing changes: the finalized slot is the settled one
	require.Equal(t, forkSlot-100, oracle.LatestSettledSlot(oracle.HoodiChainId, forkSlot-100))
}

// The block endpoints tell builder payments apart from the rest of the reward,
// and say nothing about them for blocks without one
func Test_BlockEndpoints_BuilderPayment(t *testing.T) {
	oracleInstance := oracle.NewOracle(&oracle.Config{})
	api := NewApiService(&oracle.Config{}, &config.CliConfig{}, oracleInstance, nil)

	gloasBlock := oracle.SummarizedBlock{Slot: 20, Block: 19, BlockType: oracle.OkPoolProposal, RewardType: oracle.MevBlock,
		Reward: big.NewInt(50), BuilderPaymentWei: big.NewInt(48)}
	fuluBlock := oracle.SummarizedBlock{Slot: 10, Block: 9, BlockType: oracle.OkPoolProposal, RewardType: oracle.VanilaBlock,
		Reward: big.NewInt(5)}
	oracleInstance.State().ProposedBlocks = []oracle.SummarizedBlock{fuluBlock, gloasBlock}
	oracleInstance.State().MissedBlocks = []oracle.SummarizedBlock{{Slot: 11, BlockType: oracle.MissedProposal, Reward: big.NewInt(0)}}
	oracleInstance.State().WrongFeeBlocks = []oracle.SummarizedBlock{{Slot: 12, Block: 11, BlockType: oracle.WrongFeeRecipient,
		RewardType: oracle.MevBlock, Reward: big.NewInt(7)}}

	get := func(handler func(http.ResponseWriter, *http.Request)) []map[string]any {
		w := httptest.NewRecorder()
		handler(w, httptest.NewRequest(http.MethodGet, "/", nil))
		require.Equal(t, http.StatusOK, w.Code)
		var blocks []map[string]any
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &blocks))
		return blocks
	}

	proposed := get(api.handleMemoryProposedBlocks)
	require.Len(t, proposed, 2)
	require.NotContains(t, proposed[0], "builder_payment_wei")
	require.Equal(t, "5", proposed[0]["reward_wei"])
	require.Equal(t, "48", proposed[1]["builder_payment_wei"])
	require.Equal(t, "50", proposed[1]["reward_wei"])

	all := get(api.handleMemoryAllBlocks)
	require.Len(t, all, 4)
	withPayment := 0
	for _, block := range all {
		if _, found := block["builder_payment_wei"]; found {
			withPayment++
		}
	}
	require.Equal(t, 1, withPayment)

	require.NotContains(t, get(api.handleMemoryMissedBlocks)[0], "builder_payment_wei")
	require.NotContains(t, get(api.handleMemoryWrongFeeBlocks)[0], "builder_payment_wei")
}
