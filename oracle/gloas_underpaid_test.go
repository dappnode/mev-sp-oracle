package oracle

import (
	"math/big"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/dappnode/mev-sp-oracle/utils"
	"github.com/stretchr/testify/require"
)

// A good proposal is flagged when its bid named the pool and the pool got less
// than the bid promised, counting both the enforced value and the
// execution_payment nothing enforces, or nothing at all
func Test_UnderpaidBid(t *testing.T) {
	slot := testGloasSlot + 7
	gwei := func(amount uint64) *big.Int { return utils.GweiToWei(amount) }

	bidTo := func(feeRecipient string, valueGwei uint64, executionPaymentGwei uint64) *gloas.ExecutionPayloadBid {
		bid := gloasBid(slot, 42, valueGwei, feeRecipient, 0xaa, 0xbb)
		bid.ExecutionPayment = phase0.Gwei(executionPaymentGwei)
		return bid
	}
	selfBuilt := gloasBid(slot, gloas.BuilderIndexSelfBuild, 0, testPoolAddress, 0xaa, 0xbb)

	tests := []struct {
		name      string
		bid       *gloas.ExecutionPayloadBid
		received  *big.Int
		promised  *big.Int
		underpaid bool
	}{
		{"enforced value received in full", bidTo(testPoolAddress, 100, 0), gwei(100), gwei(100), false},
		{"enforced value cancelled", bidTo(testPoolAddress, 100, 0), big.NewInt(0), gwei(100), true},
		{"payload paid what the bid said", bidTo(testPoolAddress, 0, 50), gwei(50), gwei(50), false},
		{"payload paid more than the bid said", bidTo(testPoolAddress, 0, 50), gwei(60), gwei(50), false},
		{"payload paid less than the bid said", bidTo(testPoolAddress, 0, 50), gwei(10), gwei(50), true},
		{"payload paid nothing of what the bid said", bidTo(testPoolAddress, 0, 50), big.NewInt(0), gwei(50), true},
		{"both promises count", bidTo(testPoolAddress, 100, 50), gwei(100), gwei(150), true},
		{"nothing promised, nothing received", bidTo(testPoolAddress, 0, 0), big.NewInt(0), big.NewInt(0), true},
		{"nothing promised, something received", bidTo(testPoolAddress, 0, 0), gwei(5), big.NewInt(0), false},
		{"bid names another address", bidTo(testBuilderAddress, 100, 0), big.NewInt(0), big.NewInt(0), false},
		{"self-built payload", selfBuilt, big.NewInt(0), big.NewInt(0), false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fullBlock := gloasFullBlock(t, slot, 1000, tt.bid)
			promised, underpaid := fullBlock.underpaidBid(testPoolAddress, tt.received)
			require.Equal(t, tt.promised.String(), promised.String())
			require.Equal(t, tt.underpaid, underpaid)
		})
	}

	// Before Gloas, and for a missed slot, there is no bid to hold to its word
	_, underpaid := (&FullBlock{}).underpaidBid(testPoolAddress, big.NewInt(0))
	require.False(t, underpaid)
}
