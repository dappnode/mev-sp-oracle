package oracle

import (
	"fmt"
	"math/big"
	"strings"

	api "github.com/attestantio/go-eth2-client/api/v1"
	v1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/attestantio/go-eth2-client/spec/capella"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/dappnode/mev-sp-oracle/contract"
	"github.com/dappnode/mev-sp-oracle/utils"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
)

// Whitelisted builders for each chain. A transactions that comes from any
// of those AND if its last tx in the block, its considered MEV reward.
var WhitelistedBuilders = map[uint64][]string{
	MainnetChainId: {
		"0xae0A3D884E746599BD6C893a674E556C36a47f1e",
	},
	HoleskyChainId: {},
	HoodiChainId:   {},
}

// See MevRewardInWei for more info.
// https://beaconcha.in/slot/10400574
var ExceptionSlotMainnet1 = uint64(10400574)

// https://beaconcha.in/slot/14677138
var ExceptionSlotMainnet2 = uint64(14677138)

// https://beaconcha.in/slot/14805235
// https://etherscan.io/tx/0x4dfe43fdab0f06b1725123c6ddf72c029409b74980e474ec160539ed98e622db
var ExceptionSlotMainnet3 = uint64(14805235)

// https://beaconcha.in/slot/14969158
// https://etherscan.io/tx/0x67e362717f3f80b28e92034f4ef4aa81bfc894a2ebfe81fa3017c7cdbe020c71
var ExceptionSlotMainnet4 = uint64(14969158)

// https://beaconcha.in/slot/14969540
// https://etherscan.io/tx/0xb3406038a10e07a6df7ab1795d05e0a7ba9a1e5d92d13e0114ae9eb06bfcc13e
var ExceptionSlotMainnet5 = uint64(14969540)

// Detecting forced payments changes how a block is classified, so enabling it
// retroactively would rewrite already published history: a resync from the pool
// deployment could allocate rewards that the roots onchain never included, and
// claims settle as accumulated minus claimed, so a recomputed total below what
// an address already claimed would brick its future claims.
//
// Apply the detection only from the slot where it was first deployed. Before it,
// forced payments stay handled by the exception table above, exactly as the
// oracle handled them when those roots were produced.
//
// Chains not listed here nor below, like Hoodi, run the latest detector from
// genesis. Listing Hoodi at its Gloas fork slot would turn the detection off
// for its history before the fork. As is, the Gloas path of the detector,
// which leaves builder withdrawals out, runs on Hoodi from the fork on.
var ForcedPaymentActivationSlot = map[uint64]uint64{
	MainnetChainId: 14950448,
}

// Preserve the detector used for published history. From the first affected
// slot onwards, a forced payment can occur anywhere in the block.
var AnyPositionForcedPaymentActivationSlot = map[uint64]uint64{
	MainnetChainId: 15194839,
}

func (b *FullBlock) IsAnyPositionForcedPaymentDetectionActive() bool {
	activation, found := AnyPositionForcedPaymentActivationSlot[b.ChainId]
	return !found || b.GetSlotUint64() >= activation
}

// Whether forced payment detection applies to this block. Chains with no
// recorded activation slot have no published history to preserve, so it applies
// from genesis.
func (b *FullBlock) IsForcedPaymentDetectionActive() bool {
	activationSlot, found := ForcedPaymentActivationSlot[b.ChainId]
	if !found {
		return true
	}
	return b.GetSlotUint64() >= activationSlot
}

type mevRewardException struct {
	rewardWei string
	recipient string
}

var mevRewardExceptions = map[uint64]map[uint64]mevRewardException{
	MainnetChainId: {
		// Self-destruct MEV payments to the pool do not trigger EtherReceived.
		ExceptionSlotMainnet1: {
			rewardWei: "177043568463114308",
			recipient: "0xAdFb8D27671F14f297eE94135e266aAFf8752e35",
		},
		ExceptionSlotMainnet2: {
			rewardWei: "9557629473261564",
			recipient: "0xAdFb8D27671F14f297eE94135e266aAFf8752e35",
		},
		ExceptionSlotMainnet3: {
			rewardWei: "125947079586393390",
			recipient: "0xAdFb8D27671F14f297eE94135e266aAFf8752e35",
		},
		ExceptionSlotMainnet4: {
			rewardWei: "40752704699988562",
			recipient: "0xAdFb8D27671F14f297eE94135e266aAFf8752e35",
		},
		ExceptionSlotMainnet5: {
			rewardWei: "15227018045697363",
			recipient: "0xAdFb8D27671F14f297eE94135e266aAFf8752e35",
		},
	},
}

// Create a new block with the bare minimum information
func NewFullBlock(
	consensusDuty *api.ProposerDuty,
	validator *v1.Validator,
	chainId uint64) *FullBlock {

	if consensusDuty == nil {
		log.Fatal("consensus duty can't be nil")
	}

	// Some sanity checks
	if validator == nil {
		log.Fatal("validator can't be nil, expected index: ", consensusDuty.ValidatorIndex)
	}
	if validator.Index != consensusDuty.ValidatorIndex {
		log.Fatal("Validator index mismatch between consensus duty and validator: ",
			consensusDuty.ValidatorIndex, " vs ", validator.Index)
	}

	fb := &FullBlock{
		ConsensusDuty: consensusDuty,
		Validator:     validator,
		Events: &Events{
			EtherReceived:                make([]*contract.ContractEtherReceived, 0),
			SubscribeValidator:           make([]*contract.ContractSubscribeValidator, 0),
			ClaimRewards:                 make([]*contract.ContractClaimRewards, 0),
			SetRewardRecipient:           make([]*contract.ContractSetRewardRecipient, 0),
			UnsubscribeValidator:         make([]*contract.ContractUnsubscribeValidator, 0),
			InitSmoothingPool:            make([]*contract.ContractInitSmoothingPool, 0),
			UpdatePoolFee:                make([]*contract.ContractUpdatePoolFee, 0),
			PoolFeeRecipient:             make([]*contract.ContractUpdatePoolFeeRecipient, 0),
			CheckpointSlotSize:           make([]*contract.ContractUpdateCheckpointSlotSize, 0),
			UpdateSubscriptionCollateral: make([]*contract.ContractUpdateSubscriptionCollateral, 0),
			SubmitReport:                 make([]*contract.ContractSubmitReport, 0),
			ReportConsolidated:           make([]*contract.ContractReportConsolidated, 0),
			UpdateQuorum:                 make([]*contract.ContractUpdateQuorum, 0),
			AddOracleMember:              make([]*contract.ContractAddOracleMember, 0),
			RemoveOracleMember:           make([]*contract.ContractRemoveOracleMember, 0),
			TransferGovernance:           make([]*contract.ContractTransferGovernance, 0),
			AcceptGovernance:             make([]*contract.ContractAcceptGovernance, 0),
		},
		ChainId: chainId,
	}

	return fb
}

// Add consensus data the the full block. Done always unless when the block is missed
func (b *FullBlock) SetConsensusBlock(consensusBlock *spec.VersionedSignedBeaconBlock) {
	if consensusBlock == nil {
		log.Fatal("consensus block can't be nil")
	}

	cBlockSlot, err := consensusBlock.Slot()
	if err != nil {
		log.Fatal("failed to get slot from consensus block: ", err)
	}

	if b.ConsensusDuty.Slot != cBlockSlot {
		log.Fatal("Slot mismatch between consensus duty and consensus block: ",
			b.ConsensusDuty.Slot, " vs ", cBlockSlot)
	}

	// Expand for upcoming forks
	var proposerIndex uint64
	if consensusBlock.Altair != nil {
		proposerIndex = uint64(consensusBlock.Altair.Message.ProposerIndex)
	} else if consensusBlock.Bellatrix != nil {
		proposerIndex = uint64(consensusBlock.Bellatrix.Message.ProposerIndex)
	} else if consensusBlock.Capella != nil {
		proposerIndex = uint64(consensusBlock.Capella.Message.ProposerIndex)
	} else if consensusBlock.Deneb != nil {
		proposerIndex = uint64(consensusBlock.Deneb.Message.ProposerIndex)
	} else if consensusBlock.Electra != nil {
		proposerIndex = uint64(consensusBlock.Electra.Message.ProposerIndex)
	} else if consensusBlock.Fulu != nil {
		proposerIndex = uint64(consensusBlock.Fulu.Message.ProposerIndex)
	} else if consensusBlock.Gloas != nil {
		proposerIndex = uint64(consensusBlock.Gloas.Message.ProposerIndex)
	} else {
		// go-eth2-client can decode blocks of forks this release has no rules for
		log.Fatal("Beacon block at slot ", uint64(cBlockSlot), " is of version ", consensusBlock.Version.String(),
			", which this release of the oracle does not support. Cant get proposer index")
	}

	b.checkGloasForkSlot(consensusBlock.Version, uint64(cBlockSlot))

	// Sanity check
	if uint64(b.ConsensusDuty.ValidatorIndex) != proposerIndex {
		log.Fatal("Proposer index mismatch between consensus duty and consensus block: ",
			b.ConsensusDuty.ValidatorIndex, " vs ", proposerIndex)
	}

	b.ConsensusBlock = consensusBlock
}

// Add header and receipts. Only needeed when the block i) sends reward to pool (auto/manual sub)
// or ii) the block belongs to a member of the pool. In blocks we are not interested, this can be
// skipped as fecthing this information is too expensive to do it for every single block.
func (b *FullBlock) SetHeaderAndReceipts(header *types.Header, receipts []*types.Receipt) {
	// Some sanity checks
	if header == nil || receipts == nil {
		log.Fatal("header or receipts can't be nil",
			"header: ", header, " receipts: ", receipts)
	}

	if b.ConsensusBlock == nil {
		log.Fatal("consensus block can't be nil")
	}

	if b.ConsensusDuty == nil {
		log.Fatal("consensus duty can't be nil")
	}

	if b.GetBlockNumberBigInt().Uint64() != header.Number.Uint64() {
		log.Fatal("Block number mismatch with header: ",
			b.GetBlockNumberBigInt().Uint64(), " vs ", header.Number.Uint64())
	}

	if len(receipts) != 0 {
		if b.GetBlockNumberBigInt().Uint64() != receipts[0].BlockNumber.Uint64() {
			log.Fatal("Block number mismatch with receipts: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", receipts[0].BlockNumber.Uint64())
		}
	}

	b.ExecutionHeader = header
	b.ExecutionReceipts = receipts
}

// Set the events that were triggered in this block. This shall be done always unless the block
// was missed.
func (b *FullBlock) SetEvents(events *Events) {
	// Some sanity checks
	if events == nil {
		log.Fatal("events can't be nil")
	}

	// More sanity checks, boilerplate but safe
	for _, event := range events.EtherReceived {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in etherReceived events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.SubscribeValidator {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in subscribeValidator events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.ClaimRewards {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in claimRewards events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.SetRewardRecipient {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in setRewardRecipient events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.UnsubscribeValidator {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in unsubscribeValidator events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.InitSmoothingPool {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in initSmoothingPool events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.UpdatePoolFee {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in updatePoolFee events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.PoolFeeRecipient {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in poolFeeRecipient events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.CheckpointSlotSize {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in checkpointSlotSize events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.UpdateSubscriptionCollateral {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in updateSubscriptionCollateral events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.SubmitReport {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in submitReport events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.ReportConsolidated {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in reportConsolidated events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.UpdateQuorum {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in updateQuorum events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.AddOracleMember {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in addOracleMember events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.RemoveOracleMember {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in removeOracleMember events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.TransferGovernance {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in transferGovernance events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	for _, event := range events.AcceptGovernance {
		if b.GetBlockNumberBigInt().Uint64() != event.Raw.BlockNumber {
			log.Fatal("Block number mismatch in acceptGovernance events: ",
				b.GetBlockNumberBigInt().Uint64(), " vs ", event.Raw.BlockNumber)
		}
	}

	b.Events = events

	// Special case. Temporal fix. We artificially add the MEV reward for blocks
	// whose pool payment was forced through self-destruct and emitted no event.
	// See: https://github.com/dappnode/mev-sp-oracle/pull/230
	if reward, _, isException := b.mevRewardException(); isException {
		log.WithFields(log.Fields{
			"Slot":               b.GetSlotUint64(),
			"HardcodedMevReward": reward,
		}).Warn("Special case: MEV reward hardcoded. See MevRewardInWei for more info")
		b.Events.EtherReceived = append(b.Events.EtherReceived, &contract.ContractEtherReceived{
			Sender:         common.Address{},
			DonationAmount: reward,
			Raw: types.Log{
				Address:     common.Address{},
				Topics:      []common.Hash{},
				Data:        []byte{},
				BlockNumber: 0,
				TxHash:      common.Hash{},
				TxIndex:     0,
				BlockHash:   common.Hash{},
				Index:       0,
				Removed:     false,
			},
		})
	}
}

// Returns the lowercase sender of the tx at the given index of the block, or an
// empty string if it cannot be recovered. Only meant for logging.
func (b *FullBlock) GetTxSender(index uint) string {
	txs := b.GetBlockTransactions()
	if int(index) >= len(txs) {
		return ""
	}
	tx, err := utils.DecodeTx(txs[index])
	if err != nil {
		return ""
	}
	sender, err := utils.GetTxSender(tx, b.ChainId)
	if err != nil {
		return ""
	}
	return strings.ToLower(sender.String())
}

// Returns the value and recipient of the last tx of the block, which is where
// the MEV payment is placed. Deliberately says nothing about who sent it: the
// sender heuristic in MevRewardInWei misses payments routed through an address
// that is neither the fee recipient nor a whitelisted builder, and whether the
// pool was really paid is decided by the balance delta, not by the sender.
// Returns zero and an empty recipient for empty blocks and contract creations.
func (b *FullBlock) GetLastTxValueAndRecipient() (*big.Int, string) {
	txs := b.GetBlockTransactions()
	if len(txs) == 0 {
		return big.NewInt(0), ""
	}

	tx, err := utils.DecodeTx(txs[len(txs)-1])
	if err != nil {
		log.Fatal("could not decode tx: ", err)
	}

	if tx.To() == nil {
		return big.NewInt(0), ""
	}

	return tx.Value(), strings.ToLower(tx.To().String())
}

// Returns the receipt of the last tx of the block, which is the one carrying
// the MEV payment. Nil if receipts were not fetched for this block.
func (b *FullBlock) GetLastReceipt() *types.Receipt {
	if len(b.ExecutionReceipts) == 0 {
		return nil
	}
	return b.ExecutionReceipts[len(b.ExecutionReceipts)-1]
}

// Records the evidence about a MEV payment that was forwarded to the pool
// without emitting an event. When the payment was delivered we also add the
// matching EtherReceived event, since the rest of the oracle tracks pool
// inflows through those events: GetDonations filters the MEV reward out of the
// donations with it, and RunOffchainReconciliation counts it as an asset.
//
// Unlike the hardcoded exceptions above, this event carries the real tx hash,
// block hash and sender, so the audit trail points at the actual payment.
func (b *FullBlock) SetForcedMevPayment(payment *ForcedMevPayment, poolAddress string) {
	if payment == nil {
		log.Fatal("forced mev payment can't be nil")
	}

	payment.Recipient = strings.ToLower(poolAddress)
	b.ForcedMevPayment = payment

	if !payment.Delivered {
		// Expected on almost every block: the candidate is the last tx of any
		// block, so this fires for all the blocks that have nothing to do with
		// the pool. Only the delivered case is worth reporting.
		log.WithFields(log.Fields{
			"Slot":        b.GetSlotUint64(),
			"BlockNumber": payment.BlockNumber,
			"Payer":       payment.Payer,
			"AmountWei":   payment.AmountWei,
		}).Trace("Candidate payment did not reach the pool")
		return
	}

	log.WithFields(log.Fields{
		"Slot":        b.GetSlotUint64(),
		"BlockNumber": payment.BlockNumber,
		"TxHash":      payment.TxHash,
		"Payer":       payment.Payer,
		"AmountWei":   payment.AmountWei,
	}).Info("Forced MEV payment reached the pool, proven by the pool balance delta")

	b.Events.EtherReceived = append(b.Events.EtherReceived, &contract.ContractEtherReceived{
		Sender:         common.HexToAddress(payment.Payer),
		DonationAmount: new(big.Int).Set(payment.AmountWei),
		Raw: types.Log{
			Address:     common.HexToAddress(poolAddress),
			Topics:      []common.Hash{},
			Data:        []byte{},
			BlockNumber: payment.BlockNumber,
			TxHash:      common.HexToHash(payment.TxHash),
			TxIndex:     payment.TxIndex,
			BlockHash:   common.HexToHash(payment.BlockHash),
			Removed:     false,
		},
	})
}

func (b *FullBlock) mevRewardException() (*big.Int, string, bool) {
	chainExceptions, found := mevRewardExceptions[b.ChainId]
	if !found {
		return nil, "", false
	}

	exception, found := chainExceptions[b.GetSlotUint64()]
	if !found {
		return nil, "", false
	}

	reward, ok := new(big.Int).SetString(exception.rewardWei, 10)
	if !ok {
		log.Fatal("Invalid hardcoded MEV reward: ", exception.rewardWei)
	}

	return reward, exception.recipient, true
}

// Returns if there was an mev reward and its amount and fee recipient if any
// Example: https://prater.beaconcha.in/slot/5307417 (0.53166 Eth)
func (b *FullBlock) MevRewardInWei() (*big.Int, bool, string) {

	txs := b.GetBlockTransactions()

	// Check if block is empty (no txs)
	if len(txs) == 0 {
		return big.NewInt(0), false, ""
	}

	if reward, recipient, isException := b.mevRewardException(); isException {
		log.WithFields(log.Fields{
			"Network":            b.ChainId,
			"Slot":               b.GetSlotUint64(),
			"HardcodedMevReward": reward,
			"MevRecipient":       recipient,
		}).Info("Special case: MEV reward hardcoded")

		return reward, true, recipient
	}

	// A payment proven to have reached the pool through a path that executes no
	// pool code. The sender heuristic below cannot see these: builders pay
	// through addresses that are neither the block fee recipient nor
	// whitelisted, so the balance delta is the only evidence there is.
	if b.ForcedMevPayment != nil && b.ForcedMevPayment.Delivered {
		return new(big.Int).Set(b.ForcedMevPayment.AmountWei), true, b.ForcedMevPayment.Recipient
	}

	// Get the last tx which is the one that contains the mev reward
	lastTx := txs[len(txs)-1]

	tx, err := utils.DecodeTx(lastTx)
	if err != nil {
		log.Fatal("could not decode tx: ", err)
	}

	// Its nil when its a smart contract deployment. No mev reward
	if tx.To() == nil {
		return big.NewInt(0), false, ""
	}

	sender, err := utils.GetTxSender(tx, b.ChainId)
	if err != nil {
		log.Fatal("could not get tx sender: ", err)
	}

	whitelistedBuilders, found := WhitelistedBuilders[b.ChainId]
	if !found {
		log.Fatal("Chain not found in whitelisted builders: ", b.ChainId)
	}

	// Mev rewards are sent in the last tx. This tx sender
	// matches the fee recipient of the protocol.
	// We also consider a MEV reward if the tx comes from a whitelisted builder. This
	// is rare, but has happened: https://beaconcha.in/slot/9444748
	if utils.Equals(b.GetFeeRecipient(), sender.String()) ||
		utils.IsIn(sender.String(), whitelistedBuilders) {

		if utils.IsIn(sender.String(), whitelistedBuilders) {
			log.WithFields(log.Fields{
				"LastTxSender":       sender.String(),
				"WhitelistedAddress": whitelistedBuilders,
			}).Info("Last block tx was sent by whitelisted builder")
		}
		// MEV reward can also be sent via a smart contract, in which case the
		// receiver is the pool address. Example:
		// https://etherscan.io/tx/0x6c9adaa16946d1279e0db0fc9348201c48b2f70a62ac5edfe06dc0ba2b4f3e3c
		// Note that the sender is still the protocol fee recipient, which allows us to distinguish
		// between a mev reward and a donation as the last tx of the block
		if b.Events.EtherReceived != nil {
			for _, event := range b.Events.EtherReceived {
				if event.DonationAmount.Cmp(tx.Value()) == 0 {
					return tx.Value(), true, strings.ToLower(event.Raw.Address.String())
				}
			}
		}
		return tx.Value(), true, strings.ToLower(tx.To().String())
	}

	// Otherwise, there is no MEV reward
	return big.NewInt(0), false, ""
}

// Returns if the address received any reward, its amount and its type. A reward
// can be i) mev (MEV reward) or ii) vanila (just fees as per EIP1559)
// For the oracle, a reward is either one type or the other. It cannot be both
func (b *FullBlock) GetSentRewardAndType(
	poolAddress string,
	isSubscriber bool) (*big.Int, bool, RewardType) {

	var reward *big.Int = big.NewInt(0)
	var txType RewardType = UnknownRewardType
	var wasRewardSent bool = false

	// i) check if mev reward (first as its cheaper to check)
	mevReward, mevPresent, mevRecipient := b.MevRewardInWei()

	if mevPresent {
		// there is mev, store its value and set type
		txType = MevBlock
		reward = mevReward
		wasRewardSent = false

		// if the mev reward was sent to the pool address
		if utils.Equals(mevRecipient, poolAddress) {
			wasRewardSent = true
		}

		// The reward may have reached the pool through an intermediate contract
		// that forwarded it without emitting any event, eg with SELFDESTRUCT. In
		// that case the apparent recipient is not the pool, and the only proof is
		// the pool balance delta, verified in WasForcedMevPaymentDelivered
		if !wasRewardSent && b.ForcedMevPayment != nil && b.ForcedMevPayment.Delivered {
			wasRewardSent = true
		}

		return reward, wasRewardSent, txType
	}

	// ii) check if vanila reward (calculating this is expensive as requires headers)
	// so its done only if needed. Note that this reward does not trigger EtherReceived
	// events, as its built in the protocol
	if utils.Equals(b.GetFeeRecipient(), poolAddress) || isSubscriber {
		vanilaReward, err := b.GetProposerTip()
		if err != nil {
			log.Fatal("could not get proposer tip: ", err)
		}

		if utils.Equals(b.GetFeeRecipient(), poolAddress) {
			wasRewardSent = true
		}
		txType = VanilaBlock

		// This reward is only set here, otherwise we dont realy care about it
		// and its expensive to calculate as it requires the headers
		reward = vanilaReward
	}

	return reward, wasRewardSent, txType
}

func (b *FullBlock) isAddressRewarded(address string) bool {
	if utils.Equals(b.GetFeeRecipient(), address) {
		return true
	}

	_, isMev, mevRec := b.MevRewardInWei()
	if isMev && utils.Equals(mevRec, address) {
		return true
	}
	return false
}

// The reward for vanila block is the sum of the priority fee of every tx: what
// it paid per unit of gas above the base fee, times the gas it was charged for.
// The receipts are needed since only they hold the gas each tx was charged for.
//
// This used to be calculated as all the fees paid minus gas_used * base fee,
// which relies on the block gas_used being the sum of the gas charged to each
// tx. Glamsterdam breaks that: EIP-7778 no longer subtracts refunds from the
// block gas_used and EIP-8037 makes it the largest of two gas dimensions. Before
// Glamsterdam both calculations give the same result, so past rewards hold.
func (b *FullBlock) GetProposerTip() (*big.Int, error) {

	// Ensure non nil
	if b.ExecutionReceipts == nil {
		return nil, errors.New("receipts of full block are nil, cant calculate tip")
	}

	// Ensure tx and their receipts have the same size
	if len(b.GetBlockTransactions()) != len(b.ExecutionReceipts) {
		return nil, errors.New(fmt.Sprintf("txs and receipts not the same length. txs: %d, receipts: %d",
			len(b.GetBlockTransactions()), len(b.ExecutionReceipts)))
	}

	baseFeePerGas := b.GetBaseFeePerGasBigInt()
	tips := big.NewInt(0)

	for i, rawTx := range b.GetBlockTransactions() {
		tx, err := utils.DecodeTx(rawTx)
		if err != nil {
			return nil, errors.Wrap(err, "could not decode tx")
		}
		if tx.Hash() != b.ExecutionReceipts[i].TxHash {
			return nil, errors.New(fmt.Sprintf("tx hash does not match receipt hash. tx: %s, receipt: %s",
				tx.Hash().String(), b.ExecutionReceipts[i].TxHash.String()))
		}

		// A new tx type could pay its fees differently, so better to stop than
		// to credit a wrong reward
		switch tx.Type() {
		case types.LegacyTxType, types.AccessListTxType, types.DynamicFeeTxType, types.BlobTxType, types.SetCodeTxType:
		default:
			return nil, errors.New(fmt.Sprintf("unknown tx type: %d, hash: %s", tx.Type(), tx.Hash().String()))
		}

		// As per EIP-1559: min(tip cap, fee cap - base fee). Legacy txs have both
		// caps set to their gas price
		tipPerGas, err := tx.EffectiveGasTip(baseFeePerGas)
		if err != nil {
			return nil, errors.Wrap(err, "could not get effective tip of tx "+tx.Hash().String())
		}
		gasUsed := new(big.Int).SetUint64(b.ExecutionReceipts[i].GasUsed)
		tips.Add(tips, new(big.Int).Mul(tipPerGas, gasUsed))
	}

	return tips, nil
}

// Returns the donations sent to the pool. There are two types of donations:
// normal tx: https://goerli.etherscan.io/tx/0xfeda23c2e9db46e69615a8bec74c4a9f3f9f7eb650659a13c9ad1f394c13698d
// via sc: https://goerli.etherscan.io/tx/0x277cec5bcb60852b160a29dc9082b7e18a44333194cbe9c7d7b664e4b89b8c46
// This fuction detects both by checking the tx and the EtherReceived event
func (b *FullBlock) GetDonations(poolAddress string) []*contract.ContractEtherReceived {

	// If the block was missed or its execution payload withheld, there is no
	// execution block and therefore no donations
	if !b.HasExecutionPayload() {
		return []*contract.ContractEtherReceived{}
	}

	// Leaving for reference. Donations via "normal tx" are detected with this
	//for _, rawTx := range b.GetBlockTransactions() {
	//	tx, msg, err := DecodeTx(rawTx)
	//	if err != nil {
	//		log.Fatal("could not decode tx: ", err)
	//	}
	//
	//	// msg.To() is nil for contract creation transactions
	//	if msg.To() == nil {
	//		continue
	//	}
	//
	//	// Detect possible donation. Mev rewards are filtered
	//	if Equals(msg.To().String(), poolAddress) && !Equals(msg.From().String(), b.GetFeeRecipient()) {
	//
	//		// We want pure eth transactions. If its a smart contract interaction (eg subscription)
	//		// we skip it. Otherwise subscriptions would be detected as donations.
	//		if len(msg.Data()) > 0 {
	//			continue
	//		}
	//
	//		donations = append(donations, Donation{
	//			AmountWei: msg.Value(),
	//			Block:     b.GetBlockNumber(),
	//			TxHash:    tx.Hash().String(),
	//		})
	//	}
	//}

	// EtherReceived event mixes: donations + mev rewards
	// We need to filter out mev rewards
	mevReward, isMev, mevRec := b.MevRewardInWei()

	// If no mev reward or mev reward but not to the pool. From Gloas, a payment
	// to the pool in the payload of a bid paying someone else is no reward of
	// the proposal either, see bidPaysAnotherAddress
	if !isMev || !utils.Equals(mevRec, poolAddress) || b.bidPaysAnotherAddress(poolAddress) {
		// In this case we dont expect any etherReceived event due to MEV
		// All events are donations
		return b.Events.EtherReceived
	}

	// If the pool got an mev reward, we must filter the mev reward
	// from the event, as thats not considered a donation
	filteredEvents := make([]*contract.ContractEtherReceived, 0)
	foundMev := false
	for _, etherRxEvent := range b.Events.EtherReceived {
		// Forced payments have a synthetic event with no topics. Match its
		// provenance as well as its amount so an equal-sized real donation is
		// not discarded. Keep the historical filtering before activation.
		if b.IsAnyPositionForcedPaymentDetectionActive() && b.ForcedMevPayment != nil && b.ForcedMevPayment.Delivered {
			if !foundMev && len(etherRxEvent.Raw.Topics) == 0 &&
				etherRxEvent.Raw.TxHash == common.HexToHash(b.ForcedMevPayment.TxHash) &&
				etherRxEvent.Raw.TxIndex == b.ForcedMevPayment.TxIndex &&
				etherRxEvent.DonationAmount.Cmp(mevReward) == 0 {
				foundMev = true
				continue
			}
			filteredEvents = append(filteredEvents, etherRxEvent)
			continue
		}
		if etherRxEvent.DonationAmount.Cmp(mevReward) == 0 {
			foundMev = true
			continue
		}
		filteredEvents = append(filteredEvents, etherRxEvent)
	}

	// Sanity check
	if !foundMev {
		log.Fatal("An mev reward was expected but could not find it. "+
			"Wanted reward: ", mevReward, " Events: ", b.Events.EtherReceived)
	}

	return filteredEvents
}

// Since storing the full block is expensive, we store a summarized version of it
func (b *FullBlock) SummarizedBlock(oracle *Oracle, poolAddress string) SummarizedBlock {

	// Get the withdrawal credentials and type of the validator that should propose the block
	withdrawalAddress, withdrawalType := GetWithdrawalAndType(b.Validator)

	// Init pool block, with relevant information to the pool
	poolBlock := SummarizedBlock{
		Slot:              uint64(b.ConsensusDuty.Slot),
		ValidatorIndex:    uint64(b.ConsensusDuty.ValidatorIndex),
		ValidatorKey:      b.ConsensusDuty.PubKey.String(),
		WithdrawalAddress: withdrawalAddress,
		Reward:            big.NewInt(0),
	}

	if b.ConsensusBlock == nil {
		// nil means missed proposal
		poolBlock.BlockType = MissedProposal
		return poolBlock

	} else {
		// Check if the proposer is subscribed to the pool
		isFromSubscriber := oracle.isSubscribed(b.GetProposerIndexUint64())

		// Fetch block information
		var reward *big.Int
		var correctFeeRec bool
		var rewardType RewardType
		if b.IsGloas() {
			proposal := b.gloasProposal(poolAddress, isFromSubscriber)
			if proposal.missed {
				poolBlock.BlockType = MissedProposal
				return poolBlock
			}
			reward, correctFeeRec, rewardType = proposal.reward, proposal.correctFeeRecipient, proposal.rewardType
			poolBlock.BuilderPaymentWei = proposal.builderPaymentWei
		} else {
			reward, correctFeeRec, rewardType = b.GetSentRewardAndType(poolAddress, isFromSubscriber)
		}

		// Populate common parameters
		poolBlock.Reward = reward
		poolBlock.RewardType = rewardType
		if b.HasExecutionPayload() {
			poolBlock.Block = b.GetBlockNumber()
		}

		if correctFeeRec {
			// If the fee recipient was correct
			poolBlock.BlockType = OkPoolProposal
			if withdrawalType == BlsWithdrawal {
				poolBlock.BlockType = OkPoolProposalBlsKeys
			} else if withdrawalType == Eth1Withdrawal {
				poolBlock.BlockType = OkPoolProposal
			} else if withdrawalType == ElectraWithdrawal {
				poolBlock.BlockType = OkPoolProposal
			} else {
				log.Fatal("Unknown withdrawal type: ", withdrawalType)
			}
		} else {
			// If the fee recipient was wrong
			poolBlock.BlockType = WrongFeeRecipient
		}
	}

	return poolBlock
}

// Returns the fee recipient of the block, depending on the fork version
func (b *FullBlock) GetFeeRecipient() string {
	var feeRecipient string

	if b.ConsensusBlock.Altair != nil {
		log.Fatal("Altair block has no fee recipient")
	} else if b.ConsensusBlock.Bellatrix != nil {
		feeRecipient = b.ConsensusBlock.Bellatrix.Message.Body.ExecutionPayload.FeeRecipient.String()
	} else if b.ConsensusBlock.Capella != nil {
		feeRecipient = b.ConsensusBlock.Capella.Message.Body.ExecutionPayload.FeeRecipient.String()
	} else if b.ConsensusBlock.Deneb != nil {
		feeRecipient = b.ConsensusBlock.Deneb.Message.Body.ExecutionPayload.FeeRecipient.String()
	} else if b.ConsensusBlock.Electra != nil {
		feeRecipient = b.ConsensusBlock.Electra.Message.Body.ExecutionPayload.FeeRecipient.String()
	} else if b.ConsensusBlock.Fulu != nil {
		feeRecipient = b.ConsensusBlock.Fulu.Message.Body.ExecutionPayload.FeeRecipient.String()
	} else if b.ConsensusBlock.Gloas != nil {
		feeRecipient = b.gloasExecutionPayload().FeeRecipient.String()
	} else {
		log.Fatal("Block was empty, cant get fee recipient")
	}
	return feeRecipient
}

// Returns the transactions of the block depending on the fork version
func (b *FullBlock) GetBlockTransactions() []bellatrix.Transaction {

	var transactions []bellatrix.Transaction
	if b.ConsensusBlock.Altair != nil {
		log.Fatal("Altair block has no transactions in the beacon block")
	} else if b.ConsensusBlock.Bellatrix != nil {
		transactions = b.ConsensusBlock.Bellatrix.Message.Body.ExecutionPayload.Transactions
	} else if b.ConsensusBlock.Capella != nil {
		transactions = b.ConsensusBlock.Capella.Message.Body.ExecutionPayload.Transactions
	} else if b.ConsensusBlock.Deneb != nil {
		transactions = b.ConsensusBlock.Deneb.Message.Body.ExecutionPayload.Transactions
	} else if b.ConsensusBlock.Electra != nil {
		transactions = b.ConsensusBlock.Electra.Message.Body.ExecutionPayload.Transactions
	} else if b.ConsensusBlock.Fulu != nil {
		transactions = b.ConsensusBlock.Fulu.Message.Body.ExecutionPayload.Transactions
	} else if b.ConsensusBlock.Gloas != nil {
		transactions = b.gloasExecutionPayload().Transactions
	} else {
		log.Fatal("Block was empty, cant get transactions")
	}
	return transactions
}

// Returns the block number depending on the fork version (as uint64)
func (b *FullBlock) GetBlockNumber() uint64 {
	var blockNumber uint64

	if b.ConsensusBlock.Altair != nil {
		log.Fatal("Altair block has no block number")
	} else if b.ConsensusBlock.Bellatrix != nil {
		blockNumber = b.ConsensusBlock.Bellatrix.Message.Body.ExecutionPayload.BlockNumber
	} else if b.ConsensusBlock.Capella != nil {
		blockNumber = b.ConsensusBlock.Capella.Message.Body.ExecutionPayload.BlockNumber
	} else if b.ConsensusBlock.Deneb != nil {
		blockNumber = b.ConsensusBlock.Deneb.Message.Body.ExecutionPayload.BlockNumber
	} else if b.ConsensusBlock.Electra != nil {
		blockNumber = b.ConsensusBlock.Electra.Message.Body.ExecutionPayload.BlockNumber
	} else if b.ConsensusBlock.Fulu != nil {
		blockNumber = b.ConsensusBlock.Fulu.Message.Body.ExecutionPayload.BlockNumber
	} else if b.ConsensusBlock.Gloas != nil {
		blockNumber = b.gloasExecutionPayload().BlockNumber
	} else {
		log.Fatal("Block was empty, cant get block number")
	}
	return blockNumber
}

// Returns the block number depending on the fork version (as big.Int)
func (b *FullBlock) GetBlockNumberBigInt() *big.Int {
	return new(big.Int).SetUint64(b.GetBlockNumber())
}

// Returns the slot depending on the fork version
func (b *FullBlock) GetSlot() phase0.Slot {
	var slot phase0.Slot

	if b.ConsensusBlock.Altair != nil {
		slot = b.ConsensusBlock.Altair.Message.Slot
	} else if b.ConsensusBlock.Bellatrix != nil {
		slot = b.ConsensusBlock.Bellatrix.Message.Slot
	} else if b.ConsensusBlock.Capella != nil {
		slot = b.ConsensusBlock.Capella.Message.Slot
	} else if b.ConsensusBlock.Deneb != nil {
		slot = b.ConsensusBlock.Deneb.Message.Slot
	} else if b.ConsensusBlock.Electra != nil {
		slot = b.ConsensusBlock.Electra.Message.Slot
	} else if b.ConsensusBlock.Fulu != nil {
		slot = b.ConsensusBlock.Fulu.Message.Slot
	} else if b.ConsensusBlock.Gloas != nil {
		slot = b.ConsensusBlock.Gloas.Message.Slot
	} else {
		log.Fatal("Block was empty, cant get slot")
	}
	return slot
}

func (b *FullBlock) GetSlotUint64() uint64 {
	return uint64(b.GetSlot())
}

// Returns the proposed index depending on the fork version
func (b *FullBlock) GetProposerIndex() phase0.ValidatorIndex {
	var proposerIndex phase0.ValidatorIndex

	if b.ConsensusBlock.Altair != nil {
		proposerIndex = b.ConsensusBlock.Altair.Message.ProposerIndex
	} else if b.ConsensusBlock.Bellatrix != nil {
		proposerIndex = b.ConsensusBlock.Bellatrix.Message.ProposerIndex
	} else if b.ConsensusBlock.Capella != nil {
		proposerIndex = b.ConsensusBlock.Capella.Message.ProposerIndex
	} else if b.ConsensusBlock.Deneb != nil {
		proposerIndex = b.ConsensusBlock.Deneb.Message.ProposerIndex
	} else if b.ConsensusBlock.Electra != nil {
		proposerIndex = b.ConsensusBlock.Electra.Message.ProposerIndex
	} else if b.ConsensusBlock.Fulu != nil {
		proposerIndex = b.ConsensusBlock.Fulu.Message.ProposerIndex
	} else if b.ConsensusBlock.Gloas != nil {
		proposerIndex = b.ConsensusBlock.Gloas.Message.ProposerIndex
	} else {
		log.Fatal("Block was empty, cant get proposer index")
	}
	return proposerIndex
}

func (b *FullBlock) GetProposerIndexUint64() uint64 {
	return uint64(b.GetProposerIndex())
}

// Returns the gas used depending on the fork version
func (b *FullBlock) GetGasUsed() uint64 {
	var gasUsed uint64

	if b.ConsensusBlock.Altair != nil {
		log.Fatal("Altair block has no gas used")
	} else if b.ConsensusBlock.Bellatrix != nil {
		gasUsed = b.ConsensusBlock.Bellatrix.Message.Body.ExecutionPayload.GasUsed
	} else if b.ConsensusBlock.Capella != nil {
		gasUsed = b.ConsensusBlock.Capella.Message.Body.ExecutionPayload.GasUsed
	} else if b.ConsensusBlock.Deneb != nil {
		gasUsed = b.ConsensusBlock.Deneb.Message.Body.ExecutionPayload.GasUsed
	} else if b.ConsensusBlock.Electra != nil {
		gasUsed = b.ConsensusBlock.Electra.Message.Body.ExecutionPayload.GasUsed
	} else if b.ConsensusBlock.Fulu != nil {
		gasUsed = b.ConsensusBlock.Fulu.Message.Body.ExecutionPayload.GasUsed
	} else if b.ConsensusBlock.Gloas != nil {
		gasUsed = b.gloasExecutionPayload().GasUsed
	} else {
		log.Fatal("Block was empty, cant get gas used")
	}
	return gasUsed
}

// Returns the base fee per gas depending on the fork version
func (b *FullBlock) GetBaseFeePerGas() [32]byte {
	var baseFeePerGas [32]byte

	if b.ConsensusBlock.Altair != nil {
		log.Fatal("Altair block has no base fee per gas")
	} else if b.ConsensusBlock.Bellatrix != nil {
		baseFeePerGas = b.ConsensusBlock.Bellatrix.Message.Body.ExecutionPayload.BaseFeePerGas
	} else if b.ConsensusBlock.Capella != nil {
		baseFeePerGas = b.ConsensusBlock.Capella.Message.Body.ExecutionPayload.BaseFeePerGas
	} else if b.ConsensusBlock.Deneb != nil {
		// Due to this change: https://github.com/attestantio/go-eth2-client/commit/acadd726168dac047ab3b13b4aceaf2a6103dab5
		// the base fee is no longer stored as a [32]byte little endian, but as a big endian. To avoid considering is as an special
		// case, we convert it to little endian, so that the interface is respected.
		baseFeePerGasBigEndian := b.ConsensusBlock.Deneb.Message.Body.ExecutionPayload.BaseFeePerGas.Bytes32()

		// big-endian to little-endian
		for i := 0; i < 32; i++ {
			baseFeePerGas[i] = baseFeePerGasBigEndian[32-1-i]
		}

	} else if b.ConsensusBlock.Electra != nil {
		baseFeePerGasBigEndian := b.ConsensusBlock.Electra.Message.Body.ExecutionPayload.BaseFeePerGas.Bytes32()
		for i := 0; i < 32; i++ {
			baseFeePerGas[i] = baseFeePerGasBigEndian[32-1-i]
		}

	} else if b.ConsensusBlock.Fulu != nil {
		baseFeePerGasBigEndian := b.ConsensusBlock.Fulu.Message.Body.ExecutionPayload.BaseFeePerGas.Bytes32()
		for i := 0; i < 32; i++ {
			baseFeePerGas[i] = baseFeePerGasBigEndian[32-1-i]
		}

	} else if b.ConsensusBlock.Gloas != nil {
		baseFeePerGasBigEndian := b.gloasExecutionPayload().BaseFeePerGas.Bytes32()
		for i := 0; i < 32; i++ {
			baseFeePerGas[i] = baseFeePerGasBigEndian[32-1-i]
		}

	} else {
		log.Fatal("Block was empty, cant get base fee per gas")
	}
	return baseFeePerGas
}

// Returns the base fee per gas of the block as a number, in wei
func (b *FullBlock) GetBaseFeePerGasBigInt() *big.Int {
	// GetBaseFeePerGas is little-endian, big.Int expects big-endian
	littleEndian := b.GetBaseFeePerGas()
	var bigEndian [32]byte
	for i := 0; i < 32; i++ {
		bigEndian[i] = littleEndian[32-1-i]
	}
	return new(big.Int).SetBytes(bigEndian[:])
}

// Returns the withdrawals credited by the execution payload, from Capella on
func (b *FullBlock) GetWithdrawals() ([]*capella.Withdrawal, error) {
	if b.IsGloas() {
		return b.gloasExecutionPayload().Withdrawals, nil
	}
	return b.ConsensusBlock.Withdrawals()
}

// Returns the hash of the execution block
func (b *FullBlock) GetExecutionBlockHash() (phase0.Hash32, error) {
	if b.IsGloas() {
		return b.gloasExecutionPayload().BlockHash, nil
	}
	return b.ConsensusBlock.ExecutionBlockHash()
}
