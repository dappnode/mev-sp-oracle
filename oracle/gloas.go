package oracle

import (
	"fmt"
	"math/big"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/dappnode/mev-sp-oracle/constants"
	"github.com/dappnode/mev-sp-oracle/utils"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
)

// Glamsterdam's consensus fork, Gloas, takes the execution payload out of the
// beacon block (EIP-7732). The beacon block carries a builder's bid instead,
// which commits to the payload by its hash, and the builder publishes the
// payload separately, in an envelope, a few seconds later. So a slot can end:
//   - full: its beacon block and its execution payload are part of the chain
//   - empty: only its beacon block is. There is no execution block, no txs
//   - missed: nothing was proposed, as before Gloas

// First slot of the Gloas fork on each chain. A chain must be listed before it
// forks: the oracle stops at a Gloas beacon block it can't place rather than
// processing it, so history is never computed with the wrong rules.
var GloasForkSlot = map[uint64]uint64{
	// Epoch 143616, at timestamp 1797361944. GLOAS_FORK_EPOCH in
	// https://github.com/eth-clients/hoodi/blob/main/metadata/config.yaml
	// The earlier schedule at epoch 132352 was cancelled
	HoodiChainId: 4595712,
}

// FAR_FUTURE_EPOCH, the GLOAS_FORK_EPOCH of a beacon node whose release knows
// the fork but has no date for it on its chain
const farFutureEpoch = ^uint64(0)

// Compares the Gloas fork slot configured for the chain with the fork epoch
// the beacon node reports in /eth/v1/config/spec. nodeKnowsFork is false when
// the node has no GLOAS_FORK_EPOCH at all, which is treated like a far future
// one. Returns an error when the oracle must not run, or a warning to log when
// it can but the node has to be upgraded before the fork.
func checkGloasForkSchedule(chainId uint64, nodeForkEpoch uint64, nodeKnowsFork bool,
	finalizedSlot uint64) (string, error) {

	forkSlot, configured := GloasForkSlot[chainId]
	nodeScheduled := nodeKnowsFork && nodeForkEpoch != farFutureEpoch

	switch {
	case nodeScheduled && configured:
		// Compared as epochs, an epoch close to far future would overflow as a slot
		if forkSlot%constants.SlotsInEpoch != 0 || forkSlot/constants.SlotsInEpoch != nodeForkEpoch {
			return "", errors.New(fmt.Sprintf("the beacon node has the Gloas fork at epoch %d but the oracle has "+
				"it at slot %d (epoch %d) on chain %d. One of them is wrong, fix it before running",
				nodeForkEpoch, forkSlot, forkSlot/constants.SlotsInEpoch, chainId))
		}
		return "", nil

	case nodeScheduled && !configured:
		return "", errors.New(fmt.Sprintf("the beacon node has the Gloas fork at epoch %d but the oracle has "+
			"no Gloas fork slot for chain %d. Add the fork slot to GloasForkSlot before running",
			nodeForkEpoch, chainId))

	case !nodeScheduled && configured:
		// Before the fork the node can still serve every slot the oracle needs,
		// but not once it is reached
		if forkSlot > finalizedSlot {
			return fmt.Sprintf("the oracle has the Gloas fork at slot %d (epoch %d) on chain %d but the beacon node "+
				"does not schedule it yet. Upgrade the beacon node before the fork",
				forkSlot, forkSlot/constants.SlotsInEpoch, chainId), nil
		}
		return "", errors.New(fmt.Sprintf("the oracle has the Gloas fork at slot %d (epoch %d) on chain %d, "+
			"already finalized at slot %d, but the beacon node does not schedule it. Either the beacon node is "+
			"outdated or on another chain, or the fork slot is wrong", forkSlot, forkSlot/constants.SlotsInEpoch,
			chainId, finalizedSlot))
	}
	return "", nil
}

// Whether the slot belongs to the Gloas fork on the given chain
func IsGloasSlot(chainId uint64, slot uint64) bool {
	forkSlot, found := GloasForkSlot[chainId]
	return found && slot >= forkSlot
}

// Returns the slot that must be finalized before the given slot can be
// processed. Before Gloas that is the slot itself. From Gloas on, the outcome of
// a slot is decided later: whether its execution payload was included is decided
// by the next beacon block, and whether a bid whose payload was withheld is still
// paid is decided at the end of the following epoch. Waiting until that epoch is
// finalized covers both, at the cost of trailing finality by about one epoch.
func settlementSlot(chainId uint64, slot uint64) uint64 {
	if !IsGloasSlot(chainId, slot) {
		return slot
	}
	return builderPaymentDecisionSlot(slot)
}

// Returns the latest slot that can be processed when finalizedSlot is the
// latest finalized one, ie the latest slot whose settlementSlot is not after
// it. An oracle that processed it is in sync, even if it trails finality.
func LatestSettledSlot(chainId uint64, finalizedSlot uint64) uint64 {
	forkSlot, found := GloasForkSlot[chainId]
	if !found || finalizedSlot < forkSlot {
		return finalizedSlot
	}

	// Number of epochs whose last slot is finalized. A Gloas slot of epoch e is
	// settled when the last slot of epoch e+1 is, ie when e+2 epochs are
	settledEpochs := (finalizedSlot + 1) / constants.SlotsInEpoch
	if settledEpochs >= 2 {
		latestSettledGloasSlot := (settledEpochs-1)*constants.SlotsInEpoch - 1
		if latestSettledGloasSlot >= forkSlot {
			return latestSettledGloasSlot
		}
	}

	// No Gloas slot is settled yet, but every slot before the fork is
	if forkSlot == 0 {
		return 0
	}
	return forkSlot - 1
}

// The last slot of the epoch after the given slot's one. The protocol decides
// whether a withheld payload's bid is paid in the epoch transition right after
// it, so its beacon state holds what that decision is based on
func builderPaymentDecisionSlot(slot uint64) uint64 {
	epoch := slot / constants.SlotsInEpoch
	return (epoch+2)*constants.SlotsInEpoch - 1
}

// BUILDER_PAYMENT_THRESHOLD_NUMERATOR and DENOMINATOR in the Gloas spec: the
// share of a slot's stake that must vote for a beacon block in its own slot for
// its bid to be paid when the payload is withheld
const (
	builderPaymentThresholdNumerator   = 6
	builderPaymentThresholdDenominator = 10
)

// EFFECTIVE_BALANCE_INCREMENT, the floor of the total active balance
const effectiveBalanceIncrement = phase0.Gwei(1_000_000_000)

// get_builder_payment_quorum_threshold in the Gloas spec
func builderPaymentQuorum(totalActiveBalance phase0.Gwei) phase0.Gwei {
	perSlotBalance := max(totalActiveBalance, effectiveBalanceIncrement) / phase0.Gwei(constants.SlotsInEpoch)
	return perSlotBalance * builderPaymentThresholdNumerator / builderPaymentThresholdDenominator
}

// Returns the pending payment of the bid, read from the beacon state's
// builder_pending_payments: the first half holds the payments of the previous
// epoch, the second half those of the current one. Nil if its entry is empty,
// which is what cancelling a payment does, as slashing the proposer does.
func pendingPaymentOfBid(bid *gloas.ExecutionPayloadBid, proposerIndex phase0.ValidatorIndex,
	pendingPayments []*gloas.BuilderPendingPayment, ofCurrentEpoch bool) (*gloas.BuilderPendingPayment, error) {

	if uint64(len(pendingPayments)) != 2*constants.SlotsInEpoch {
		return nil, errors.New(fmt.Sprintf("expected %d builder pending payments, got %d",
			2*constants.SlotsInEpoch, len(pendingPayments)))
	}

	index := uint64(bid.Slot) % constants.SlotsInEpoch
	if ofCurrentEpoch {
		index += constants.SlotsInEpoch
	}
	payment := pendingPayments[index]

	if payment == nil || payment.Withdrawal == nil || payment.Withdrawal.Amount == 0 {
		return nil, nil
	}

	if payment.Withdrawal.BuilderIndex != bid.BuilderIndex ||
		payment.Withdrawal.Amount != bid.Value ||
		payment.Withdrawal.FeeRecipient != bid.FeeRecipient ||
		payment.ProposerIndex != proposerIndex {
		return nil, errors.New(fmt.Sprintf("builder pending payment of slot %d does not match its bid. "+
			"payment: %s, bid: %s", bid.Slot, payment.String(), bid.String()))
	}
	return payment, nil
}

// Whether the protocol pays the bid of a full slot, whose execution payload the
// next beacon block built on. That block settles the payment before processing
// anything else (apply_parent_execution_payload), so it is paid unless it was
// cancelled before: only a slashing of the proposer included in its own beacon
// block can do that, which happens to validators running on two machines, whose
// slashing evidence their own node then includes.
//
// pendingPayments must come from the beacon state right after the beacon block
// of the bid's slot. When the next beacon block is two epochs later or more,
// the protocol appends the payment directly, regardless of that state.
func isIncludedBidPaid(bid *gloas.ExecutionPayloadBid, proposerIndex phase0.ValidatorIndex,
	nextBlockSlot uint64, pendingPayments []*gloas.BuilderPendingPayment) (bool, error) {

	bidEpoch := uint64(bid.Slot) / constants.SlotsInEpoch
	if nextBlockSlot/constants.SlotsInEpoch >= bidEpoch+2 {
		return true, nil
	}

	payment, err := pendingPaymentOfBid(bid, proposerIndex, pendingPayments, true)
	if err != nil {
		return false, err
	}
	return payment != nil, nil
}

// Whether the protocol pays a bid whose execution payload was withheld. It
// does if the votes its beacon block got in its own slot reach the quorum,
// unless the payment was cancelled before, as slashing the proposer does.
//
// pendingPayments and totalActiveBalance must come from the beacon state at
// builderPaymentDecisionSlot, which is just before the protocol decides it in
// process_builder_pending_payments. Effective balances only change after that
// step, so the quorum calculated here is the one the protocol uses.
func isWithheldBidPaid(bid *gloas.ExecutionPayloadBid, proposerIndex phase0.ValidatorIndex,
	pendingPayments []*gloas.BuilderPendingPayment, totalActiveBalance phase0.Gwei) (bool, error) {

	// By then the bid's epoch is the previous one
	payment, err := pendingPaymentOfBid(bid, proposerIndex, pendingPayments, false)
	if err != nil || payment == nil {
		return false, err
	}
	return payment.Weight >= builderPaymentQuorum(totalActiveBalance), nil
}

// Whether a withheld bid can be paid at all, going only by its pending payment.
// It cannot when the payment was cancelled, as slashing the proposer does, nor
// when it got no vote: the quorum is never zero, see builderPaymentQuorum. In
// both cases the bid is not paid whatever the total active balance is, so the
// caller can skip fetching it. See isWithheldBidPaid for pendingPayments
func withheldBidCanBePaid(bid *gloas.ExecutionPayloadBid, proposerIndex phase0.ValidatorIndex,
	pendingPayments []*gloas.BuilderPendingPayment) (bool, error) {

	payment, err := pendingPaymentOfBid(bid, proposerIndex, pendingPayments, false)
	if err != nil || payment == nil {
		return false, err
	}
	return payment.Weight > 0, nil
}

// Whether the beacon block of this slot is a Gloas one, ie carries a bid
// instead of the execution payload
func (b *FullBlock) IsGloas() bool {
	return b.ConsensusBlock != nil && b.ConsensusBlock.Version >= spec.DataVersionGloas
}

// Whether the slot has an execution payload in the chain, and with it txs,
// events and an execution block number. False for missed and empty slots
func (b *FullBlock) HasExecutionPayload() bool {
	if b.ConsensusBlock == nil {
		return false
	}
	return !b.IsGloas() || b.ExecutionPayload != nil
}

// Returns the bid the proposer included in its beacon block. Only for Gloas
func (b *FullBlock) GetExecutionPayloadBid() *gloas.ExecutionPayloadBid {
	if !b.IsGloas() {
		log.Fatal("only Gloas beacon blocks carry a bid, slot: ", b.ConsensusDuty.Slot)
	}
	return b.ConsensusBlock.Gloas.Message.Body.SignedExecutionPayloadBid.Message
}

// Whether the proposer built its own execution payload instead of picking a
// builder's bid
func (b *FullBlock) IsSelfBuilt() bool {
	return b.GetExecutionPayloadBid().BuilderIndex == gloas.BuilderIndexSelfBuild
}

// Whether the bid promised a payment to the given address. A self-built
// payload promises none, its proposer collects the tips instead
func (b *FullBlock) BidPromisesPaymentTo(address string) bool {
	bid := b.GetExecutionPayloadBid()
	return !b.IsSelfBuilt() && bid.Value > 0 && utils.Equals(bid.FeeRecipient.String(), address)
}

// Whether the bid promised a payment to an address other than the pool. The
// proposer then chose to be paid elsewhere, which is a wrong fee recipient
// whatever its payload sent the pool: a few wei of tips to the pool must not
// cover a payment the proposer kept. False before Gloas, for self-built
// payloads, and for bids of value 0, whose payment comes in the payload
func (b *FullBlock) bidPaysAnotherAddress(poolAddress string) bool {
	if !b.IsGloas() || b.IsSelfBuilt() {
		return false
	}
	bid := b.GetExecutionPayloadBid()
	return bid.Value > 0 && !utils.Equals(bid.FeeRecipient.String(), poolAddress)
}

// Returns the tips the payload sent to the pool as its fee recipient that are
// not part of the proposal's reward, zero otherwise. They are in the pool, so
// they are shared as a donation, see handleTipDonation.
//
// Whenever the payload's fee recipient is the pool, its tips reach the pool and
// must be allocated exactly once. They are the proposal's reward only when it
// is a correct one of type VanilaBlock. In any other case they are donated: the
// bid paid another address, or the payload's last tx looks like a MEV payment
// so its reward is that tx (which then comes with its own event, allocated
// either as the reward or as a donation, see GetDonations) and leaves the tips
// out. A tx's value is never part of its tips, so nothing is counted twice.
// Only from Gloas: before it the reward is calculated as it always was
func (b *FullBlock) GetDonatedTips(poolAddress string) *big.Int {
	if !b.IsGloas() || !b.HasExecutionPayload() || !utils.Equals(b.GetFeeRecipient(), poolAddress) {
		return big.NewInt(0)
	}
	// With the pool as fee recipient, whether the proposer is subscribed makes
	// no difference to the proposal
	proposal := b.gloasProposal(poolAddress, false)
	if proposal.correctFeeRecipient && proposal.rewardType == VanilaBlock {
		return big.NewInt(0)
	}
	tips, err := b.GetProposerTip()
	if err != nil {
		log.Fatal("could not get proposer tip: ", err)
	}
	return tips
}

// For a proposal judged good that brought the pool receivedWei, returns what
// its bid promised the pool and whether the pool got less than that, or nothing
// at all. A bid promises its value, which the protocol pays, plus its
// execution_payment, which the builder says its payload will pay and nothing
// enforces. Not underpaid, with a zero promise, when the payload is self-built
// or the bid names another address: those are judged by other rules
func (b *FullBlock) underpaidBid(poolAddress string, receivedWei *big.Int) (*big.Int, bool) {
	if !b.IsGloas() || b.IsSelfBuilt() {
		return big.NewInt(0), false
	}
	bid := b.GetExecutionPayloadBid()
	if !utils.Equals(bid.FeeRecipient.String(), poolAddress) {
		return big.NewInt(0), false
	}
	promisedWei := new(big.Int).Add(utils.GweiToWei(uint64(bid.Value)), utils.GweiToWei(uint64(bid.ExecutionPayment)))
	return promisedWei, receivedWei.Sign() == 0 || receivedWei.Cmp(promisedWei) < 0
}

// Records the payment the bid promised to the pool, and whether the protocol
// pays it
func (b *FullBlock) SetBuilderPayment(paid bool) {
	bid := b.GetExecutionPayloadBid()
	b.BuilderPayment = &BuilderPayment{
		Slot:          uint64(bid.Slot),
		ProposerIndex: b.GetProposerIndexUint64(),
		BuilderIndex:  uint64(bid.BuilderIndex),
		AmountWei:     utils.GweiToWei(uint64(bid.Value)),
		Paid:          paid,
	}
}

// Adds the execution payload of a full slot. It must be the payload the bid in
// the beacon block committed to
func (b *FullBlock) SetExecutionPayload(envelope *gloas.ExecutionPayloadEnvelope) {
	if envelope == nil || envelope.Payload == nil {
		log.Fatal("execution payload envelope can't be nil")
	}

	bid := b.GetExecutionPayloadBid()
	payload := envelope.Payload

	if payload.BlockHash != bid.BlockHash {
		log.Fatal("Execution payload does not match the bid. Payload: ", payload.BlockHash.String(),
			" bid: ", bid.BlockHash.String())
	}
	if envelope.BuilderIndex != bid.BuilderIndex {
		log.Fatal("Execution payload was not published by the builder of the bid. Envelope: ",
			envelope.BuilderIndex, " bid: ", bid.BuilderIndex)
	}
	if payload.SlotNumber != uint64(bid.Slot) {
		log.Fatal("Execution payload slot does not match the bid slot: ", payload.SlotNumber, " vs ", bid.Slot)
	}

	b.ExecutionPayload = payload
}

// Returns the execution payload of a Gloas slot. Stops when the slot is empty:
// any caller reaching here should have checked HasExecutionPayload first
func (b *FullBlock) gloasExecutionPayload() *gloas.ExecutionPayload {
	if b.ExecutionPayload == nil {
		log.Fatal("Slot ", b.ConsensusDuty.Slot, " is empty, it has no execution payload")
	}
	return b.ExecutionPayload
}

// Checks that the beacon block version matches the fork the slot belongs to.
// A Gloas beacon block on a chain with no fork slot configured, or with the
// wrong one, means GloasForkSlot has to be updated before processing on
func (b *FullBlock) checkGloasForkSlot(blockVersion spec.DataVersion, slot uint64) {
	isGloasBlock := blockVersion >= spec.DataVersionGloas
	if isGloasBlock != IsGloasSlot(b.ChainId, slot) {
		forkSlot, configured := GloasForkSlot[b.ChainId]
		log.WithFields(log.Fields{
			"Slot":                slot,
			"ChainId":             b.ChainId,
			"BlockVersion":        blockVersion.String(),
			"GloasForkSlot":       forkSlot,
			"GloasForkConfigured": configured,
		}).Fatal("Beacon block version does not match the configured Gloas fork slot, update GloasForkSlot")
	}
}

// How a Gloas proposal went for the pool
type gloasProposal struct {
	// Counts as missed: nothing reached the pool and no execution payload was
	// included, so the proposer's beacon block was most likely late
	missed bool

	// The proposer pointed its proposal at the pool
	correctFeeRecipient bool

	// Everything the proposal sent to the pool, and its type
	reward     *big.Int
	rewardType RewardType

	// The part of reward paid from the builder's deposit, nil if none. It
	// reaches the pool as a withdrawal instead of through the payload
	builderPaymentWei *big.Int
}

// Classifies a Gloas proposal and adds up what it sent to the pool. The
// proposer is accountable for what it chose: the bid and where it pays, or the
// fee recipient when it built its own payload. It is not for what the builder
// failed to do, like withholding the payload or skipping a promised payment.
func (b *FullBlock) gloasProposal(poolAddress string, isSubscriber bool) gloasProposal {
	if b.IsSelfBuilt() {
		// The proposer's own payload, judged as before Gloas
		if !b.HasExecutionPayload() {
			return gloasProposal{missed: true, reward: big.NewInt(0)}
		}
		reward, sent, rewardType := b.GetSentRewardAndType(poolAddress, isSubscriber)
		return gloasProposal{correctFeeRecipient: sent, reward: reward, rewardType: rewardType}
	}

	// The proposer chose a bid paying someone else. Whatever the payload sent
	// the pool is shared as a donation instead, see GetDonatedTips
	bid := b.GetExecutionPayloadBid()
	if b.bidPaysAnotherAddress(poolAddress) {
		return gloasProposal{correctFeeRecipient: false, reward: utils.GweiToWei(uint64(bid.Value)), rewardType: MevBlock}
	}

	proposal := gloasProposal{reward: big.NewInt(0), rewardType: MevBlock}

	if b.BuilderPayment != nil && b.BuilderPayment.Paid {
		proposal.builderPaymentWei = new(big.Int).Set(b.BuilderPayment.AmountWei)
		proposal.reward.Add(proposal.reward, proposal.builderPaymentWei)
	}

	// Whatever the payload itself sent to the pool: a tx paying the bid's
	// execution_payment, or the tips if the builder made the pool its fee
	// recipient. Builders keep the tips otherwise, so they don't count
	payloadPaidPool := false
	if b.HasExecutionPayload() {
		payloadReward, sent, payloadRewardType := b.GetSentRewardAndType(poolAddress, false)
		if sent {
			payloadPaidPool = true
			proposal.reward.Add(proposal.reward, payloadReward)
			proposal.rewardType = payloadRewardType
		}
	}

	if utils.Equals(bid.FeeRecipient.String(), poolAddress) {
		// A withheld payload whose payment was dropped sent nothing
		if !b.HasExecutionPayload() && proposal.builderPaymentWei == nil {
			return gloasProposal{missed: true, reward: big.NewInt(0)}
		}
		proposal.correctFeeRecipient = true
		return proposal
	}

	// A bid of value 0 naming someone else, eg a trusted bid paid by a tx in
	// its payload. Should the payload have paid the pool, that ETH is credited
	// as before Gloas, otherwise it would be left unallocated
	if payloadPaidPool {
		proposal.correctFeeRecipient = true
		return proposal
	}
	return gloasProposal{correctFeeRecipient: false, reward: utils.GweiToWei(uint64(bid.Value)), rewardType: MevBlock}
}
