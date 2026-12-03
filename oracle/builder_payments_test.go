package oracle

import (
	"encoding/json"
	"math/big"
	"strings"
	"testing"

	v1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/attestantio/go-eth2-client/spec/capella"
	"github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/dappnode/mev-sp-oracle/contract"
	"github.com/dappnode/mev-sp-oracle/metrics"
	"github.com/dappnode/mev-sp-oracle/utils"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/prometheus/client_golang/prometheus/testutil"
	log "github.com/sirupsen/logrus"
	logtest "github.com/sirupsen/logrus/hooks/test"
	"github.com/stretchr/testify/require"
)

// The withdrawal that pays a builder payment of amountGwei to address
func builderWithdrawal(builderIndex uint64, address string, amountGwei uint64) *capella.Withdrawal {
	return &capella.Withdrawal{
		Index:          capella.WithdrawalIndex(builderIndex),
		ValidatorIndex: builderIndexFlag | phase0.ValidatorIndex(builderIndex),
		Address:        executionAddress(address),
		Amount:         phase0.Gwei(amountGwei),
	}
}

// The sweep of a validator's balance, as before Gloas
func validatorWithdrawal(validatorIndex uint64, address string, amountGwei uint64) *capella.Withdrawal {
	return &capella.Withdrawal{
		ValidatorIndex: phase0.ValidatorIndex(validatorIndex),
		Address:        executionAddress(address),
		Amount:         phase0.Gwei(amountGwei),
	}
}

func inFlightPayment(slot uint64, builderIndex uint64, amountGwei uint64) *BuilderPayment {
	return &BuilderPayment{Slot: slot, ProposerIndex: 1, BuilderIndex: builderIndex, AmountWei: utils.GweiToWei(amountGwei), Paid: true}
}

func Test_IsBuilderWithdrawal(t *testing.T) {
	require.True(t, isBuilderWithdrawal(builderWithdrawal(42, testPoolAddress, 1)))
	require.True(t, isBuilderWithdrawal(builderWithdrawal(0, testPoolAddress, 1)))
	require.False(t, isBuilderWithdrawal(validatorWithdrawal(42, testPoolAddress, 1)))
	// Validator indices are far from reaching the flag
	require.False(t, isBuilderWithdrawal(validatorWithdrawal(uint64(builderIndexFlag)-1, testPoolAddress, 1)))
}

func Test_BuilderWithdrawalsTo(t *testing.T) {
	poolPayment := builderWithdrawal(42, testPoolAddress, 48_200_000)
	otherPoolPayment := builderWithdrawal(7, strings.ToLower(testPoolAddress), 31_000_000)

	fullBlock := gloasScenario{builder: 42, bidFeeRecipient: testPoolAddress, included: true, payloadFeeRecipient: testBuilderAddress,
		withdrawals: []*capella.Withdrawal{
			validatorWithdrawal(5, "0x1111111111111111111111111111111111111111", 18_000_000),
			poolPayment,
			builderWithdrawal(43, testBuilderAddress, 10_000_000),
			// A validator sweeping to the pool is not a builder payment
			validatorWithdrawal(6, testPoolAddress, 1_000_000),
			otherPoolPayment,
		}}.block(t)

	require.Equal(t, []*capella.Withdrawal{poolPayment, otherPoolPayment}, fullBlock.BuilderWithdrawalsTo(testPoolAddress))
	require.Equal(t, utils.GweiToWei(48_200_000+31_000_000), fullBlock.BuilderWithdrawalsWeiTo(testPoolAddress))

	t.Run("empty slot", func(t *testing.T) {
		empty := gloasScenario{builder: 42, bidFeeRecipient: testPoolAddress}.block(t)
		require.Empty(t, empty.BuilderWithdrawalsTo(testPoolAddress))
		require.Zero(t, empty.BuilderWithdrawalsWeiTo(testPoolAddress).Sign())
	})

	t.Run("before Gloas", func(t *testing.T) {
		fulu := buildMevBlock(t, 100, 1000, 7, testPoolAddress, big.NewInt(1))
		require.Empty(t, fulu.BuilderWithdrawalsTo(testPoolAddress))
	})
}

func Test_SettleArrivedBuilderPayments(t *testing.T) {
	blockPaying := func(t *testing.T, withdrawals ...*capella.Withdrawal) *FullBlock {
		return gloasScenario{builder: gloas.BuilderIndexSelfBuild, bidFeeRecipient: testPoolAddress, included: true,
			payloadFeeRecipient: testBuilderAddress, withdrawals: withdrawals}.block(t)
	}
	// Settles expecting every builder withdrawal to the pool to match a payment
	settles := func(t *testing.T, oracle *Oracle, fullBlock *FullBlock) {
		t.Helper()
		donations, err := oracle.settleArrivedBuilderPayments(fullBlock)
		require.NoError(t, err)
		require.Empty(t, donations)
	}

	t.Run("settles the arrived payment only", func(t *testing.T) {
		oracle := gloasTestOracle(t)
		first, second := inFlightPayment(10, 42, 48_200_000), inFlightPayment(11, 7, 31_000_000)
		oracle.state.InFlightBuilderPayments = []*BuilderPayment{first, second}

		settles(t, oracle, blockPaying(t, builderWithdrawal(7, testPoolAddress, 31_000_000)))
		require.Equal(t, []*BuilderPayment{first}, oracle.state.InFlightBuilderPayments)
	})

	t.Run("several in the same payload", func(t *testing.T) {
		oracle := gloasTestOracle(t)
		oracle.state.InFlightBuilderPayments = []*BuilderPayment{inFlightPayment(10, 42, 48_200_000), inFlightPayment(11, 7, 31_000_000)}

		settles(t, oracle, blockPaying(t,
			builderWithdrawal(42, testPoolAddress, 48_200_000), builderWithdrawal(7, testPoolAddress, 31_000_000)))
		require.Empty(t, oracle.state.InFlightBuilderPayments)
		require.Zero(t, oracle.inFlightBuilderPaymentsWei().Sign())
	})

	t.Run("identical payments settle one at a time", func(t *testing.T) {
		oracle := gloasTestOracle(t)
		oracle.state.InFlightBuilderPayments = []*BuilderPayment{inFlightPayment(10, 42, 1_000), inFlightPayment(11, 42, 1_000)}

		settles(t, oracle, blockPaying(t, builderWithdrawal(42, testPoolAddress, 1_000)))
		require.Len(t, oracle.state.InFlightBuilderPayments, 1)
	})

	t.Run("withdrawals that are not builder payments to the pool are ignored", func(t *testing.T) {
		oracle := gloasTestOracle(t)
		payment := inFlightPayment(10, 42, 48_200_000)
		oracle.state.InFlightBuilderPayments = []*BuilderPayment{payment}

		settles(t, oracle, blockPaying(t,
			builderWithdrawal(42, testBuilderAddress, 48_200_000), validatorWithdrawal(42, testPoolAddress, 48_200_000)))
		require.Equal(t, []*BuilderPayment{payment}, oracle.state.InFlightBuilderPayments)
	})

	t.Run("zero amount withdrawals move nothing and are ignored", func(t *testing.T) {
		oracle := gloasTestOracle(t)
		settles(t, oracle, blockPaying(t, builderWithdrawal(42, testPoolAddress, 0)))
		require.Empty(t, oracle.state.InFlightBuilderPayments)
	})

	t.Run("a payment never credited is returned as a donation", func(t *testing.T) {
		oracle := gloasTestOracle(t)
		payment := inFlightPayment(10, 42, 48_200_000)
		oracle.state.InFlightBuilderPayments = []*BuilderPayment{payment}

		// The first one matches, the second does not
		unexpected := builderWithdrawal(42, testPoolAddress, 1)
		unexpected.Index = 9876
		fullBlock := blockPaying(t, builderWithdrawal(42, testPoolAddress, 48_200_000), unexpected)
		donations, err := oracle.settleArrivedBuilderPayments(fullBlock)
		require.NoError(t, err)
		require.Equal(t, []*BuilderWithdrawalDonation{{Slot: testProposalSlot, Block: 5000, WithdrawalIndex: 9876,
			BuilderIndex: 42, AmountWei: utils.GweiToWei(1)}}, donations)
		require.Empty(t, oracle.state.InFlightBuilderPayments)
		// Only shared once handled, see handleBuilderWithdrawalDonations
		require.Empty(t, oracle.state.BuilderWithdrawalDonations)
	})

	t.Run("a payment judged unpaid is rejected without touching the state", func(t *testing.T) {
		oracle := gloasTestOracle(t)
		payment := inFlightPayment(10, 42, 48_200_000)
		unpaid := &BuilderPayment{Slot: 11, ProposerIndex: 1, BuilderIndex: 7, AmountWei: utils.GweiToWei(31_000_000)}
		oracle.state.InFlightBuilderPayments = []*BuilderPayment{payment}
		oracle.state.RecentUnpaidBuilderPayments = []*BuilderPayment{unpaid}

		// The first one matches, but the slot is rejected as a whole
		_, err := oracle.settleArrivedBuilderPayments(blockPaying(t,
			builderWithdrawal(42, testPoolAddress, 48_200_000), builderWithdrawal(7, testPoolAddress, 31_000_000)))
		require.ErrorContains(t, err, "matches the builder payment of slot 11 the oracle judged unpaid")
		require.Equal(t, []*BuilderPayment{payment}, oracle.state.InFlightBuilderPayments)
		require.Equal(t, []*BuilderPayment{unpaid}, oracle.state.RecentUnpaidBuilderPayments)
	})

	t.Run("a payment in flight is matched before an unpaid one", func(t *testing.T) {
		oracle := gloasTestOracle(t)
		oracle.state.InFlightBuilderPayments = []*BuilderPayment{inFlightPayment(12, 7, 31_000_000)}
		oracle.state.RecentUnpaidBuilderPayments = []*BuilderPayment{
			{Slot: 11, ProposerIndex: 1, BuilderIndex: 7, AmountWei: utils.GweiToWei(31_000_000)}}

		settles(t, oracle, blockPaying(t, builderWithdrawal(7, testPoolAddress, 31_000_000)))
		require.Empty(t, oracle.state.InFlightBuilderPayments)
	})

	t.Run("an unpaid payment of another builder or amount does not match", func(t *testing.T) {
		oracle := gloasTestOracle(t)
		oracle.state.RecentUnpaidBuilderPayments = []*BuilderPayment{
			{Slot: 11, ProposerIndex: 1, BuilderIndex: 7, AmountWei: utils.GweiToWei(31_000_000)}}

		donations, err := oracle.settleArrivedBuilderPayments(blockPaying(t,
			builderWithdrawal(8, testPoolAddress, 31_000_000), builderWithdrawal(7, testPoolAddress, 31_000_001)))
		require.NoError(t, err)
		require.Len(t, donations, 2)
	})
}

func Test_RunOnchainReconciliation_CountsInFlightBuilderPayments(t *testing.T) {
	oracle := gloasTestOracle(t)
	oracle.state.PoolAccumulatedFees = utils.GweiToWei(100_000_000)
	oracle.state.InFlightBuilderPayments = []*BuilderPayment{inFlightPayment(10, 42, 30_000_000)}

	// The pool holds what it owes minus what is still on its way
	require.NoError(t, oracle.RunOnchainReconciliation(utils.GweiToWei(70_000_000), nil))
	require.ErrorContains(t, oracle.RunOnchainReconciliation(utils.GweiToWei(100_000_000), nil), "dont match")

	// Once the payment arrives the pool holds everything
	oracle.state.InFlightBuilderPayments = nil
	require.NoError(t, oracle.RunOnchainReconciliation(utils.GweiToWei(100_000_000), nil))
}

// The slots of the worked example: a builder payment credited in one slot
// reaches the pool slots later, and a withheld payload's one even an epoch
// later. Both reconciliations hold at every step, with the pool balance
// following what really reaches it.
func Test_BuilderPayments_FromCreditToArrival(t *testing.T) {
	slot := testProposalSlot
	oracle := gloasTestOracle(t)
	oracle.addSubscription(uint64(testProposer), "0x1111111111111111111111111111111111111111", "0x")
	poolBalance := big.NewInt(0)

	process := func(t *testing.T, fullBlock *FullBlock) {
		t.Helper()
		_, err := oracle.AdvanceStateToNextSlot(fullBlock)
		require.NoError(t, err)
		require.NoError(t, oracle.RunOffchainReconciliation())
		require.NoError(t, oracle.RunOnchainReconciliation(poolBalance, nil))
	}

	// Slot 1: builder 42's payload is included. 0.0482 ETH is owed
	process(t, gloasScenario{slot: slot, builder: 42, bidValueGwei: 48_200_000, bidFeeRecipient: testPoolAddress, included: true,
		payloadFeeRecipient: testBuilderAddress, blockNumber: 5000}.block(t))
	require.Equal(t, utils.GweiToWei(48_200_000), oracle.inFlightBuilderPaymentsWei())

	// Slot 2: builder 7 withholds its payload, but the beacon block got its
	// votes and the protocol pays 0.031 ETH. The slot is empty, so slot 1's
	// payment can't reach the pool yet
	process(t, gloasScenario{slot: slot + 1, builder: 7, bidValueGwei: 31_000_000, bidFeeRecipient: testPoolAddress,
		withheldPaid: true}.block(t))
	require.Equal(t, utils.GweiToWei(48_200_000+31_000_000), oracle.inFlightBuilderPaymentsWei())
	require.Equal(t, uint64(5000), oracle.state.LatestProcessedBlock)

	// Slot 3: missed by another validator
	credentials := make([]byte, 32)
	credentials[0] = 1
	process(t, NewFullBlock(&v1.ProposerDuty{Slot: phase0.Slot(slot + 2), ValidatorIndex: 2000},
		&v1.Validator{Index: 2000, Validator: &phase0.Validator{WithdrawalCredentials: credentials}}, HoodiChainId))

	// Slot 4: a self-built payload with the pool as fee recipient carries slot
	// 1's payment. The pool receives it and the tips in the same block
	selfBuilt := gloasScenario{slot: slot + 3, builder: gloas.BuilderIndexSelfBuild, bidFeeRecipient: testPoolAddress, included: true,
		payloadFeeRecipient: testPoolAddress, tipsToPayloadFeeRec: true, blockNumber: 5001,
		withdrawals: []*capella.Withdrawal{builderWithdrawal(42, testPoolAddress, 48_200_000)}}.block(t)
	poolBalance.Add(poolBalance, utils.GweiToWei(48_200_000))
	poolBalance.Add(poolBalance, tipsOf(t, selfBuilt))
	process(t, selfBuilt)
	require.Equal(t, utils.GweiToWei(31_000_000), oracle.inFlightBuilderPaymentsWei())
	require.Equal(t, uint64(5001), oracle.state.LatestProcessedBlock)

	// An epoch later, slot 2's payment arrives in whatever payload comes
	// next. Here a relay's, whose promised execution payment never came
	poolBalance.Add(poolBalance, utils.GweiToWei(31_000_000))
	process(t, gloasScenario{slot: slot + 4, builder: 43, bidFeeRecipient: testPoolAddress, included: true,
		payloadFeeRecipient: testBuilderAddress, blockNumber: 5002,
		withdrawals: []*capella.Withdrawal{builderWithdrawal(7, testPoolAddress, 31_000_000)}}.block(t))
	require.Empty(t, oracle.state.InFlightBuilderPayments)
	require.Equal(t, uint64(5002), oracle.state.LatestProcessedBlock)

	// Slots 1, 2, 4 and 5 were valid proposals, slot 3 was missed
	require.Len(t, oracle.state.ProposedBlocks, 4)
	require.Equal(t, Active, oracle.state.Validators[uint64(testProposer)].ValidatorStatus)
}

// The forced payment detector reads the pool balance across the block. A
// builder payment arriving in it must count as explained, not as a forced one
func Test_DetectForcedMevPayment_BuilderWithdrawals(t *testing.T) {
	payment := builderWithdrawal(42, testPoolAddress, 48_200_000)
	paymentWei := utils.GweiToWei(48_200_000)
	before := decimal(t, "1000000000000000000")

	t.Run("builder payment alone", func(t *testing.T) {
		fullBlock := gloasScenario{builder: 43, bidFeeRecipient: testBuilderAddress, included: true, payloadFeeRecipient: testBuilderAddress,
			withdrawals: []*capella.Withdrawal{payment}}.block(t)
		o, _ := newForcedPaymentRPC(t, fullBlock, before, new(big.Int).Add(before, paymentWei), nil)

		require.NoError(t, o.DetectForcedMevPayment(fullBlock))
		require.Nil(t, fullBlock.ForcedMevPayment)
	})

	t.Run("a validator withdrawal to the pool is still rejected", func(t *testing.T) {
		fullBlock := gloasScenario{builder: 43, bidFeeRecipient: testBuilderAddress, included: true, payloadFeeRecipient: testBuilderAddress,
			withdrawals: []*capella.Withdrawal{validatorWithdrawal(42, testPoolAddress, 48_200_000)}}.block(t)
		o, _ := newForcedPaymentRPC(t, fullBlock, before, new(big.Int).Add(before, paymentWei), nil)

		require.ErrorContains(t, o.DetectForcedMevPayment(fullBlock), "credits a consensus withdrawal to the pool")
	})

	t.Run("builder payment and a forced payment in the same block", func(t *testing.T) {
		forced := big.NewInt(3_000_000_000_000_000)
		builderKey, err := crypto.GenerateKey()
		require.NoError(t, err)
		forwarder := common.HexToAddress(titanForwarder)
		chainId := new(big.Int).SetUint64(HoodiChainId)
		tx, err := types.SignNewTx(builderKey, types.LatestSignerForChainID(chainId), &types.DynamicFeeTx{
			ChainID: chainId, GasTipCap: big.NewInt(0), GasFeeCap: big.NewInt(0), Gas: 21000, To: &forwarder, Value: forced,
		})
		require.NoError(t, err)
		raw, err := tx.MarshalBinary()
		require.NoError(t, err)

		bid := gloasBid(testProposalSlot, 43, 0, testPoolAddress, 0xaa, 0xbb)
		fullBlock := gloasFullBlock(t, testProposalSlot, testProposer, bid)
		fullBlock.SetExecutionPayload(gloasEnvelope(bid, 5000, crypto.PubkeyToAddress(builderKey.PublicKey).Hex(),
			[]bellatrix.Transaction{raw}, []*capella.Withdrawal{payment}))
		receipt := &types.Receipt{TxHash: tx.Hash(), BlockNumber: big.NewInt(5000), BlockHash: common.Hash(bid.BlockHash),
			TransactionIndex: 0, Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{}}

		after := new(big.Int).Add(before, paymentWei)
		after.Add(after, forced)
		o, _ := newForcedPaymentRPC(t, fullBlock, before, after, receipt)

		require.NoError(t, o.DetectForcedMevPayment(fullBlock))
		require.NotNil(t, fullBlock.ForcedMevPayment)
		require.Equal(t, forced, fullBlock.ForcedMevPayment.AmountWei)
	})
}

// States saved before Gloas have none of the new fields, and must load with
// their hash intact. States with builder payments in flight must round trip
func Test_StateHash_BuilderPaymentFields(t *testing.T) {
	newState := func(oracle *Oracle) *OracleState {
		return &OracleState{
			PoolAccumulatedFees:      big.NewInt(0),
			Validators:               make(map[uint64]*ValidatorInfo),
			CommitedStates:           make(map[uint64]*OnchainState),
			SubscriptionEvents:       make([]*contract.ContractSubscribeValidator, 0),
			UnsubscriptionEvents:     make([]*contract.ContractUnsubscribeValidator, 0),
			EtherReceivedEvents:      make([]*contract.ContractEtherReceived, 0),
			Donations:                make([]*contract.ContractEtherReceived, 0),
			ProposedBlocks:           []SummarizedBlock{{Slot: 10, Block: 9, Reward: big.NewInt(5), RewardType: VanilaBlock, BlockType: OkPoolProposal}},
			MissedBlocks:             make([]SummarizedBlock, 0),
			WrongFeeBlocks:           make([]SummarizedBlock, 0),
			PoolFeesPercentOver10000: oracle.cfg.PoolFeesPercentOver10000,
			PoolAddress:              oracle.cfg.PoolAddress,
			Network:                  oracle.cfg.Network,
			PoolFeesAddress:          oracle.cfg.PoolFeesAddress,
			CheckPointSizeInSlots:    oracle.cfg.CheckPointSizeInSlots,
			DeployedBlock:            oracle.cfg.DeployedBlock,
			DeployedSlot:             oracle.cfg.DeployedSlot,
			CollateralInWei:          oracle.cfg.CollateralInWei,
		}
	}

	t.Run("state from before Gloas", func(t *testing.T) {
		oracle := testOracle(Hoodi, 500)
		rawBytes, err := serializeStateWithHash(newState(oracle))
		require.NoError(t, err)
		require.NotContains(t, string(rawBytes), "builder_payment")
		require.NotContains(t, string(rawBytes), "builder_withdrawal")
		require.NotContains(t, string(rawBytes), "tip_donations")

		found, err := oracle.LoadFromBytes(rawBytes)
		require.NoError(t, err)
		require.True(t, found)
	})

	t.Run("state with builder payments", func(t *testing.T) {
		oracle := testOracle(Hoodi, 500)
		state := newState(oracle)
		state.ProposedBlocks[0].BuilderPaymentWei = big.NewInt(3)
		state.InFlightBuilderPayments = []*BuilderPayment{inFlightPayment(10, 42, 48_200_000)}
		rawBytes, err := serializeStateWithHash(state)
		require.NoError(t, err)

		found, err := oracle.LoadFromBytes(rawBytes)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, big.NewInt(3), oracle.state.ProposedBlocks[0].BuilderPaymentWei)
		require.Equal(t, utils.GweiToWei(48_200_000), oracle.state.InFlightBuilderPayments[0].AmountWei)
	})

	t.Run("state with unpaid builder payments and builder withdrawal donations", func(t *testing.T) {
		oracle := testOracle(Hoodi, 500)
		state := newState(oracle)
		unpaid := &BuilderPayment{Slot: 11, ProposerIndex: 1, BuilderIndex: 7, AmountWei: utils.GweiToWei(31_000_000)}
		donation := &BuilderWithdrawalDonation{Slot: 12, Block: 10, WithdrawalIndex: 777, BuilderIndex: 42, AmountWei: utils.GweiToWei(5)}
		state.RecentUnpaidBuilderPayments = []*BuilderPayment{unpaid}
		state.BuilderWithdrawalDonations = []*BuilderWithdrawalDonation{donation}
		tips := &TipDonation{Slot: 13, Block: 11, ProposerIndex: 1000, AmountWei: big.NewInt(7)}
		state.TipDonations = []*TipDonation{tips}
		rawBytes, err := serializeStateWithHash(state)
		require.NoError(t, err)

		found, err := oracle.LoadFromBytes(rawBytes)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, []*BuilderPayment{unpaid}, oracle.state.RecentUnpaidBuilderPayments)
		require.Equal(t, []*BuilderWithdrawalDonation{donation}, oracle.state.BuilderWithdrawalDonations)
		require.Equal(t, []*TipDonation{tips}, oracle.state.TipDonations)
	})

	t.Run("emptied lists are omitted again", func(t *testing.T) {
		oracle := testOracle(Hoodi, 500)
		state := newState(oracle)
		state.InFlightBuilderPayments = []*BuilderPayment{}
		state.RecentUnpaidBuilderPayments = []*BuilderPayment{}
		rawBytes, err := serializeStateWithHash(state)
		require.NoError(t, err)
		require.NotContains(t, string(rawBytes), "builder_payment")
	})
}

// A cancelled payment is never tracked, so the onchain reconciliation does not
// count ETH that will never come
func Test_AdvanceStateToNextSlot_CancelledPaymentIsNotTracked(t *testing.T) {
	oracle := gloasTestOracle(t)
	oracle.addSubscription(uint64(testProposer), "0x1111111111111111111111111111111111111111", "0x")

	fullBlock := gloasScenario{builder: 42, bidValueGwei: testBidValueGwei, bidFeeRecipient: testPoolAddress, included: true,
		paymentCancelled: true, payloadFeeRecipient: testBuilderAddress}.block(t)
	_, err := oracle.AdvanceStateToNextSlot(fullBlock)
	require.NoError(t, err)

	require.Empty(t, oracle.state.InFlightBuilderPayments)
	require.NoError(t, oracle.RunOffchainReconciliation())
	require.NoError(t, oracle.RunOnchainReconciliation(big.NewInt(0), nil))
}

func Test_WarnAboutLateBuilderPayments(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()

	oracle := gloasTestOracle(t)
	oracle.state.InFlightBuilderPayments = []*BuilderPayment{inFlightPayment(1000, 42, 1), inFlightPayment(1100, 7, 1)}

	countWarnings := func(processedSlot uint64) int {
		hook.Reset()
		oracle.warnAboutLateBuilderPayments(processedSlot)
		warnings := 0
		for _, entry := range hook.AllEntries() {
			if entry.Level == log.WarnLevel {
				warnings++
			}
		}
		return warnings
	}

	// Once per epoch, for each payment in flight for more than 4 epochs
	require.Equal(t, 0, countWarnings(1120))
	require.Equal(t, 1, countWarnings(1152))
	require.Equal(t, 0, countWarnings(1153))
	require.Equal(t, 2, countWarnings(1248))
}

// A builder withdrawal to the pool that pays no credited payment is shared
// exactly as a donation of the same amount would be, recorded, logged as a
// warning and counted, and both reconciliations still hold to the wei
func Test_AdvanceStateToNextSlot_UnexpectedBuilderWithdrawalIsADonation(t *testing.T) {
	hook := logtest.NewGlobal()
	defer hook.Reset()

	subscribe := func(oracle *Oracle) {
		for i := uint64(1); i <= 3; i++ {
			oracle.addSubscription(i, "0x1111111111111111111111111111111111111111", "0x")
		}
	}
	donationGwei := uint64(1_234_567_891)
	donationWei := utils.GweiToWei(donationGwei)
	unexpected := builderWithdrawal(42, testPoolAddress, donationGwei)
	unexpected.Index = 777

	// A slot of a proposer not in the pool, whose payload carries the withdrawal
	slotWith := func(withdrawals []*capella.Withdrawal) *FullBlock {
		return gloasScenario{builder: 43, bidValueGwei: 1, bidFeeRecipient: testBuilderAddress, included: true,
			payloadFeeRecipient: testBuilderAddress, withdrawals: withdrawals}.block(t)
	}

	oracle := gloasTestOracle(t)
	subscribe(oracle)
	countBefore := testutil.ToFloat64(metrics.UnexpectedBuilderWithdrawals)
	_, err := oracle.AdvanceStateToNextSlot(slotWith([]*capella.Withdrawal{unexpected}))
	require.NoError(t, err)

	// The same slot, with an EtherReceived donation of the same amount instead
	twin := gloasTestOracle(t)
	subscribe(twin)
	_, err = twin.AdvanceStateToNextSlot(slotWith(nil))
	require.NoError(t, err)
	twin.handleDonations([]*contract.ContractEtherReceived{{DonationAmount: new(big.Int).Set(donationWei)}})

	require.Equal(t, twin.state.PoolAccumulatedFees, oracle.state.PoolAccumulatedFees)
	require.Positive(t, oracle.state.PoolAccumulatedFees.Sign())
	for index, validator := range twin.state.Validators {
		require.Equal(t, validator.PendingRewardsWei, oracle.state.Validators[index].PendingRewardsWei)
		require.Positive(t, validator.PendingRewardsWei.Sign())
	}

	require.Equal(t, []*BuilderWithdrawalDonation{{Slot: testProposalSlot, Block: 5000, WithdrawalIndex: 777,
		BuilderIndex: 42, AmountWei: donationWei}}, oracle.state.BuilderWithdrawalDonations)
	// It has no event nor tx, so it is not mixed with the EtherReceived ones
	require.Empty(t, oracle.state.Donations)
	require.Empty(t, oracle.state.EtherReceivedEvents)

	require.Equal(t, countBefore+1, testutil.ToFloat64(metrics.UnexpectedBuilderWithdrawals))

	warned := false
	for _, entry := range hook.AllEntries() {
		if entry.Level == log.WarnLevel && entry.Data["Type"] == "BuilderWithdrawalDonation" {
			warned = true
			require.Equal(t, testProposalSlot, entry.Data["Slot"])
			require.Equal(t, uint64(5000), entry.Data["BlockNumber"])
			require.Equal(t, uint64(42), entry.Data["BuilderIndex"])
			require.Equal(t, donationWei, entry.Data["AmountWei"])
			require.Equal(t, uint64(777), entry.Data["WithdrawalIndex"])
		}
	}
	require.True(t, warned, "the donation must be logged as a warning")

	// The pool holds the withdrawal, and the oracle owes exactly that
	require.NoError(t, oracle.RunOffchainReconciliation())
	require.NoError(t, oracle.RunOnchainReconciliation(donationWei, nil))
	require.ErrorContains(t, oracle.RunOnchainReconciliation(big.NewInt(0), nil), "dont match")
}

// A withdrawal that pays a builder payment the oracle judged unpaid proves the
// verdict wrong: the oracle stops at that slot instead of calling it a
// donation. Once the window is over, the same withdrawal is a donation
func Test_AdvanceStateToNextSlot_WithdrawalOfAnUnpaidBuilderPayment(t *testing.T) {
	newOracle := func(t *testing.T) *Oracle {
		oracle := gloasTestOracle(t)
		oracle.addSubscription(uint64(testProposer), "0x1111111111111111111111111111111111111111", "0x")

		// The bid of this slot pays the pool, but the protocol cancelled it
		_, err := oracle.AdvanceStateToNextSlot(gloasScenario{builder: 42, bidValueGwei: testBidValueGwei,
			bidFeeRecipient: testPoolAddress, included: true, paymentCancelled: true,
			payloadFeeRecipient: testBuilderAddress}.block(t))
		require.NoError(t, err)
		require.Empty(t, oracle.state.InFlightBuilderPayments)
		require.Len(t, oracle.state.RecentUnpaidBuilderPayments, 1)
		require.False(t, oracle.state.RecentUnpaidBuilderPayments[0].Paid)
		return oracle
	}
	// The next slots: payloads of other builders, paying someone else
	slot := func(slot uint64, withdrawals ...*capella.Withdrawal) *FullBlock {
		return gloasScenario{slot: slot, builder: 43, bidValueGwei: 1, bidFeeRecipient: testBuilderAddress, included: true,
			payloadFeeRecipient: testBuilderAddress, blockNumber: 5001, withdrawals: withdrawals}.block(t)
	}
	arrives := builderWithdrawal(42, testPoolAddress, testBidValueGwei)

	t.Run("within the window the oracle stops", func(t *testing.T) {
		oracle := newOracle(t)
		before, err := json.Marshal(oracle.state)
		require.NoError(t, err)

		_, err = oracle.AdvanceStateToNextSlot(slot(testProposalSlot+1, arrives))
		require.ErrorContains(t, err, "judged unpaid")

		after, err := json.Marshal(oracle.state)
		require.NoError(t, err)
		require.JSONEq(t, string(before), string(after))
	})

	t.Run("at the end of the window the oracle stops", func(t *testing.T) {
		oracle := newOracle(t)
		last := testProposalSlot + unpaidBuilderPaymentWindowSlots
		for s := testProposalSlot + 1; s < last; s++ {
			_, err := oracle.AdvanceStateToNextSlot(slot(s))
			require.NoError(t, err)
		}
		_, err := oracle.AdvanceStateToNextSlot(slot(last, arrives))
		require.ErrorContains(t, err, "judged unpaid")
	})

	t.Run("after the window it is a donation", func(t *testing.T) {
		oracle := newOracle(t)
		last := testProposalSlot + unpaidBuilderPaymentWindowSlots
		for s := testProposalSlot + 1; s <= last; s++ {
			_, err := oracle.AdvanceStateToNextSlot(slot(s))
			require.NoError(t, err)
		}
		// Forgotten once the last slot of its window is processed
		require.Empty(t, oracle.state.RecentUnpaidBuilderPayments)

		_, err := oracle.AdvanceStateToNextSlot(slot(last+1, arrives))
		require.NoError(t, err)
		require.Empty(t, oracle.state.RecentUnpaidBuilderPayments)
		require.Len(t, oracle.state.BuilderWithdrawalDonations, 1)
		require.NoError(t, oracle.RunOffchainReconciliation())
		require.NoError(t, oracle.RunOnchainReconciliation(utils.GweiToWei(testBidValueGwei), nil))
	})
}

func Test_ForgetOldUnpaidBuilderPayments(t *testing.T) {
	oracle := gloasTestOracle(t)
	older := &BuilderPayment{Slot: 1000, BuilderIndex: 42, AmountWei: big.NewInt(1)}
	newer := &BuilderPayment{Slot: 1100, BuilderIndex: 7, AmountWei: big.NewInt(1)}
	oracle.state.RecentUnpaidBuilderPayments = []*BuilderPayment{older, newer}

	oracle.forgetOldUnpaidBuilderPayments(1000 + unpaidBuilderPaymentWindowSlots - 1)
	require.Equal(t, []*BuilderPayment{older, newer}, oracle.state.RecentUnpaidBuilderPayments)

	oracle.forgetOldUnpaidBuilderPayments(1000 + unpaidBuilderPaymentWindowSlots)
	require.Equal(t, []*BuilderPayment{newer}, oracle.state.RecentUnpaidBuilderPayments)

	oracle.forgetOldUnpaidBuilderPayments(1100 + unpaidBuilderPaymentWindowSlots)
	require.Empty(t, oracle.state.RecentUnpaidBuilderPayments)
}

// The late builder payments are published every slot, not only once per
// epoch like the warning
func Test_UpdateLateBuilderPaymentsMetrics(t *testing.T) {
	oracle := gloasTestOracle(t)
	oracle.state.InFlightBuilderPayments = []*BuilderPayment{inFlightPayment(1000, 42, 48_200_000), inFlightPayment(1100, 7, 31_000_000)}

	check := func(processedSlot uint64, count int, amountGwei uint64) {
		t.Helper()
		oracle.updateLateBuilderPaymentsMetrics(processedSlot)
		require.Equal(t, float64(count), testutil.ToFloat64(metrics.LateBuilderPayments))
		amount, _ := new(big.Float).SetInt(utils.GweiToWei(amountGwei)).Float64()
		require.Equal(t, amount, testutil.ToFloat64(metrics.LateBuilderPaymentsWei))
	}

	check(1000+lateBuilderPaymentSlots, 0, 0)
	check(1000+lateBuilderPaymentSlots+1, 1, 48_200_000)
	check(1100+lateBuilderPaymentSlots+1, 2, 48_200_000+31_000_000)

	// Back to zero once they arrive
	oracle.state.InFlightBuilderPayments = nil
	check(1100+lateBuilderPaymentSlots+2, 0, 0)

	// Set by every processed slot
	_, err := oracle.AdvanceStateToNextSlot(gloasScenario{builder: 43, bidValueGwei: 1, bidFeeRecipient: testBuilderAddress, included: true,
		payloadFeeRecipient: testBuilderAddress}.block(t))
	require.NoError(t, err)
	oracle.state.InFlightBuilderPayments = []*BuilderPayment{inFlightPayment(1, 42, 5)}
	_, err = oracle.AdvanceStateToNextSlot(gloasScenario{slot: testProposalSlot + 1, builder: 43, bidValueGwei: 1,
		bidFeeRecipient: testBuilderAddress, included: true, payloadFeeRecipient: testBuilderAddress, blockNumber: 5001}.block(t))
	require.NoError(t, err)
	require.Equal(t, float64(1), testutil.ToFloat64(metrics.LateBuilderPayments))
}
