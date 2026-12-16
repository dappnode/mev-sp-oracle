package oracle

import (
	"fmt"
	"math/big"

	"github.com/attestantio/go-eth2-client/spec/capella"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/dappnode/mev-sp-oracle/constants"
	"github.com/dappnode/mev-sp-oracle/metrics"
	"github.com/dappnode/mev-sp-oracle/utils"
	"github.com/pkg/errors"
	log "github.com/sirupsen/logrus"
)

// A builder's payment to the pool is credited when its slot is processed, but
// it reaches the pool later, as a withdrawal in another execution payload (see
// gloas.go). Until then it is in flight: the oracle already owes it to the
// validators, but the pool doesn't hold it yet. This file keeps track of them.

// BUILDER_INDEX_FLAG in the Gloas spec. Builder withdrawals reuse the
// validator index field of the withdrawal, with this bit set
const builderIndexFlag = phase0.ValidatorIndex(1 << 40)

// Whether the withdrawal pays a builder payment rather than a validator's
func isBuilderWithdrawal(withdrawal *capella.Withdrawal) bool {
	return withdrawal.ValidatorIndex&builderIndexFlag != 0
}

// Returns the builder payments the execution payload of the slot paid to the
// given address. Empty before Gloas and for slots without a payload
func (b *FullBlock) BuilderWithdrawalsTo(address string) []*capella.Withdrawal {
	if !b.IsGloas() || !b.HasExecutionPayload() {
		return nil
	}
	received := make([]*capella.Withdrawal, 0)
	for _, withdrawal := range b.gloasExecutionPayload().Withdrawals {
		// A zero amount moves no ETH, so there is nothing to match
		if withdrawal.Amount > 0 && isBuilderWithdrawal(withdrawal) && utils.Equals(withdrawal.Address.String(), address) {
			received = append(received, withdrawal)
		}
	}
	return received
}

// Total amount of the builder payments the slot paid to the given address
func (b *FullBlock) BuilderWithdrawalsWeiTo(address string) *big.Int {
	total := big.NewInt(0)
	for _, withdrawal := range b.BuilderWithdrawalsTo(address) {
		total.Add(total, utils.GweiToWei(uint64(withdrawal.Amount)))
	}
	return total
}

// Starts tracking a builder payment just credited to the pool
func (or *Oracle) trackBuilderPayment(payment *BuilderPayment) {
	or.state.InFlightBuilderPayments = append(or.state.InFlightBuilderPayments, payment)
	log.WithFields(log.Fields{
		"Slot":         payment.Slot,
		"BuilderIndex": payment.BuilderIndex,
		"AmountWei":    payment.AmountWei,
	}).Info("Builder payment to the pool credited, waiting for its withdrawal")
}

// Stops tracking the builder payments whose withdrawal reached the pool in the
// execution payload of this slot, and returns the builder withdrawals to the
// pool that paid none of them, to be shared as donations, see
// handleBuilderWithdrawalDonations. Those are not expected: a builder exiting
// with the pool as its execution address would send one.
//
// Except when one matches a payment the oracle judged unpaid shortly before:
// that verdict was then wrong, and the proposal it was based on is already
// processed, so the slot is rejected and the state left untouched.
//
// A payment is matched by builder and amount. When two in flight share both,
// which one is matched first makes no difference to the books.
func (or *Oracle) settleArrivedBuilderPayments(fullBlock *FullBlock) ([]*BuilderWithdrawalDonation, error) {
	withdrawals := fullBlock.BuilderWithdrawalsTo(or.cfg.PoolAddress)
	if len(withdrawals) == 0 {
		return nil, nil
	}

	remaining := append([]*BuilderPayment{}, or.state.InFlightBuilderPayments...)
	arrived := make([]*BuilderPayment, 0, len(withdrawals))
	donations := make([]*BuilderWithdrawalDonation, 0)

	for _, withdrawal := range withdrawals {
		builderIndex := uint64(withdrawal.ValidatorIndex &^ builderIndexFlag)
		amountWei := utils.GweiToWei(uint64(withdrawal.Amount))

		matched := -1
		for i, payment := range remaining {
			if payment.BuilderIndex == builderIndex && payment.AmountWei.Cmp(amountWei) == 0 {
				matched = i
				break
			}
		}
		if matched >= 0 {
			arrived = append(arrived, remaining[matched])
			remaining = append(remaining[:matched], remaining[matched+1:]...)
			continue
		}

		for _, unpaid := range or.state.RecentUnpaidBuilderPayments {
			if unpaid.BuilderIndex == builderIndex && unpaid.AmountWei.Cmp(amountWei) == 0 {
				return nil, errors.New(fmt.Sprintf("withdrawal %d in block %d pays %s wei from builder %d to the pool, "+
					"which matches the builder payment of slot %d the oracle judged unpaid. That verdict was wrong, "+
					"fix it before processing on", withdrawal.Index, fullBlock.GetBlockNumber(), amountWei, builderIndex, unpaid.Slot))
			}
		}

		donations = append(donations, &BuilderWithdrawalDonation{
			Slot:            fullBlock.GetSlotUint64(),
			Block:           fullBlock.GetBlockNumber(),
			WithdrawalIndex: uint64(withdrawal.Index),
			BuilderIndex:    builderIndex,
			AmountWei:       amountWei,
		})
	}

	or.state.InFlightBuilderPayments = remaining
	for _, payment := range arrived {
		log.WithFields(log.Fields{
			"Slot":         payment.Slot,
			"BuilderIndex": payment.BuilderIndex,
			"AmountWei":    payment.AmountWei,
			"ArrivalBlock": fullBlock.GetBlockNumber(),
		}).Info("Builder payment reached the pool")
	}
	return donations, nil
}

// Shares among the eligible validators the builder withdrawals to the pool that
// paid no credited payment, exactly as a donation, and records them. That ETH
// is in the pool, so leaving it unallocated would lock it forever. Each one is
// logged as a warning and counted in a metric to alert on, since none is
// expected and each deserves a look.
func (or *Oracle) handleBuilderWithdrawalDonations(donations []*BuilderWithdrawalDonation) {
	for _, donation := range donations {
		or.increaseAllPendingRewards(donation.AmountWei)
		or.state.BuilderWithdrawalDonations = append(or.state.BuilderWithdrawalDonations, donation)
		metrics.UnexpectedBuilderWithdrawals.Inc()
		log.WithFields(log.Fields{
			"Slot":            donation.Slot,
			"BlockNumber":     donation.Block,
			"BuilderIndex":    donation.BuilderIndex,
			"AmountWei":       donation.AmountWei,
			"WithdrawalIndex": donation.WithdrawalIndex,
			"Type":            "BuilderWithdrawalDonation",
		}).Warn("[Reward] Builder withdrawal to the pool paid no credited builder payment, shared as a donation")
	}
}

// How long a builder payment to the pool judged unpaid is remembered, counted
// from its slot. Had it been paid after all, the protocol would have queued its
// withdrawal at the next beacon block if its payload was included, or at the
// end of the epoch after its own if withheld. Queued builder withdrawals come
// first in every execution payload, up to 15 each. Each slot's bid is paid at
// most once, so on average at most one withdrawal is queued per slot, but they
// can come in bursts: an epoch transition can queue up to 32 withheld payments
// at once, on top of the one the next beacon block settles. Such a burst
// drains in three full payloads, so the queue only lags for long while most
// payloads are missing: the payment arrives within about two epochs plus a few
// slots, plus any run of empty slots.
//
// Eight epochs leaves six of margin over that, twice the late payment warning.
// A longer window would mostly catch other withdrawals of the same builder and
// amount, like its exit, and stop the oracle for nothing. It also bounds the
// state: at most one entry per slot, and in practice only the rare bids to the
// pool the protocol dropped.
const unpaidBuilderPaymentWindowSlots = 8 * 32

// Remembers a builder payment to the pool the oracle judged unpaid, see
// unpaidBuilderPaymentWindowSlots
func (or *Oracle) rememberUnpaidBuilderPayment(payment *BuilderPayment) {
	or.state.RecentUnpaidBuilderPayments = append(or.state.RecentUnpaidBuilderPayments, payment)
	log.WithFields(log.Fields{
		"Slot":          payment.Slot,
		"ProposerIndex": payment.ProposerIndex,
		"BuilderIndex":  payment.BuilderIndex,
		"AmountWei":     payment.AmountWei,
	}).Info("Builder payment to the pool not paid by the protocol, not credited")
}

// Forgets the unpaid builder payments whose window ends with the slot just
// processed. So a withdrawal is checked against each payment judged unpaid in
// the window slots after it, see settleArrivedBuilderPayments
func (or *Oracle) forgetOldUnpaidBuilderPayments(processedSlot uint64) {
	if len(or.state.RecentUnpaidBuilderPayments) == 0 {
		return
	}
	recent := make([]*BuilderPayment, 0, len(or.state.RecentUnpaidBuilderPayments))
	for _, payment := range or.state.RecentUnpaidBuilderPayments {
		if processedSlot < payment.Slot+unpaidBuilderPaymentWindowSlots {
			recent = append(recent, payment)
		}
	}
	or.state.RecentUnpaidBuilderPayments = recent
}

// A builder payment reaches the pool within about two epochs of its slot: in
// the next full payload, or after the end of the next epoch if its payload was
// withheld. One still in flight long after may never arrive, and meanwhile it
// counts as an asset in the onchain reconciliation, so it is worth a look.
//
// This only warns. Stopping would be wrong: slots are processed in order, so
// the oracle could never reach the one where a slow payment finally lands.
const lateBuilderPaymentSlots = 4 * 32

// Returns the builder payments still in flight long after their slot
func (or *Oracle) lateBuilderPayments(processedSlot uint64) []*BuilderPayment {
	late := make([]*BuilderPayment, 0)
	for _, payment := range or.state.InFlightBuilderPayments {
		if processedSlot > payment.Slot+lateBuilderPaymentSlots {
			late = append(late, payment)
		}
	}
	return late
}

// Publishes how many builder payments are late and their amount, every slot,
// so an alert can fire on them. See lateBuilderPaymentSlots
func (or *Oracle) updateLateBuilderPaymentsMetrics(processedSlot uint64) {
	late := or.lateBuilderPayments(processedSlot)
	lateWei := big.NewInt(0)
	for _, payment := range late {
		lateWei.Add(lateWei, payment.AmountWei)
	}
	metrics.LateBuilderPayments.Set(float64(len(late)))
	lateWeiFloat, _ := new(big.Float).SetInt(lateWei).Float64()
	metrics.LateBuilderPaymentsWei.Set(lateWeiFloat)
}

// Warns, once per epoch, about the builder payments still in flight long
// after their slot
func (or *Oracle) warnAboutLateBuilderPayments(processedSlot uint64) {
	if processedSlot%constants.SlotsInEpoch != 0 {
		return
	}
	for _, payment := range or.lateBuilderPayments(processedSlot) {
		log.WithFields(log.Fields{
			"Slot":          payment.Slot,
			"BuilderIndex":  payment.BuilderIndex,
			"AmountWei":     payment.AmountWei,
			"SlotsInFlight": processedSlot - payment.Slot,
		}).Warn("Builder payment credited long ago still has not reached the pool, check it was paid")
	}
}

// Warns about a proposal judged good whose bid named the pool and brought it
// less than it promised, or nothing. The proposal stays good: a proposer is not
// at fault for a builder that pays less than it said. But a validator can run
// its own builder, promise the pool whatever it likes in execution_payment and
// keep the block, and a single block cannot tell the two apart. So each case is
// logged and counted in a metric, for someone to look at who repeats it
func (or *Oracle) warnAboutUnderpaidBid(fullBlock *FullBlock, block SummarizedBlock) {
	if block.BlockType != OkPoolProposal && block.BlockType != OkPoolProposalBlsKeys {
		return
	}
	promisedWei, underpaid := fullBlock.underpaidBid(or.cfg.PoolAddress, block.Reward)
	if !underpaid {
		return
	}
	bid := fullBlock.GetExecutionPayloadBid()
	metrics.UnderpaidBids.Inc()
	log.WithFields(log.Fields{
		"Slot":                block.Slot,
		"BlockNumber":         block.Block,
		"ValIndex":            block.ValidatorIndex,
		"BuilderIndex":        uint64(bid.BuilderIndex),
		"BidValueWei":         utils.GweiToWei(uint64(bid.Value)),
		"ExecutionPaymentWei": utils.GweiToWei(uint64(bid.ExecutionPayment)),
		"PromisedWei":         promisedWei,
		"ReceivedWei":         block.Reward,
		"Type":                "UnderpaidBid",
	}).Warn("[Reward] Bid naming the pool brought it less than it promised, the proposal stays good")
}

// Total amount of the builder payments credited but not in the pool yet
func (or *Oracle) inFlightBuilderPaymentsWei() *big.Int {
	total := big.NewInt(0)
	for _, payment := range or.state.InFlightBuilderPayments {
		total.Add(total, payment.AmountWei)
	}
	return total
}
