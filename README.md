# mev-sp-oracle


[**Smooth**](https://smooth.dappnode.io/) is made of:

- [mev-sp-contracts](https://github.com/dappnode/mev-sp-contracts): contains the smoothing pool contracts where validators must send their rewards to, used to subscribe/unsubscribe and claim their share.
- [mev-sp-oracle](https://github.com/dappnode/mev-sp-oracle): contains the rewards calculation algorithm and utilities to both update the merkle root of the tree and create proofs to be used in the smart contract for claiming rewards.
- [mev-sp-fe](https://github.com/dappnode/mev-sp-fe): contains a frontend that allows to interact with the oracle in a user friendly way.

## Description

This software allows anyone to reconstruct the same state as the one available in [smooth.dappnode.io](https://smooth.dappnode.io/), which is just provided for convenience. Using a consensus + execution client and this oracle, you will be able to calculate the rewards of all subscribed validators, generate your own Merkle proofs, and use them to claim your rewards, without relaying in any 3rd party hosted service. Technical details of the implementation can be found in the [specification](https://github.com/dappnode/mev-sp-oracle/blob/main/spec/README.md).

## Build from source

```
go build
./mev-sp-oracle --help
```

## Docker images

```
docker pull dappnode/mev-sp-oracle:1.0.8
```

## Roles

The oracle can run in two modes:
* **Updater**: Updates the Merkle root onchain. Only whitelisted addresses are allowed to update said root.
* **Verifier**: Calculates all balances and generates proofs. To be used by anyone. Optional.

## Running Your Smooth Oracle

You need a consensus + execution client + point the oracle to Smooth mainnet contract`0xAdFb8D27671F14f297eE94135e266aAFf8752e35`. Note that the consensus client shall be running in archival mode, `slots-per-restore-point=512` is enough. It will take some time to sync.
```
./mev-sp-oracle \
--consensus-endpoint="http://127.0.0.1:3500" \
--execution-endpoint="http://127.0.0.1:8545" \
--pool-address=0xAdFb8D27671F14f297eE94135e266aAFf8752e35 \
--relayers-endpoints=https://NOTNEEDED \
--log-level=debug \
--dry-run
```

### Glamsterdam (Gloas)

From the Gloas fork on, the execution payload is no longer part of the beacon block (EIP-7732), and builder payments reach the pool as withdrawals. On top of the above, the nodes must:

* Run a consensus client release that supports Gloas and serves `/eth/v1/beacon/execution_payload_envelopes/{block_id}` and `/eth/v1/beacon/states/{state_id}/builder_pending_payments`, for past slots too.
* Keep running both nodes as archive nodes, as before: the oracle reads past beacon states and the pool balance at past execution blocks.
* Serve `/eth/v2/debug/beacon/states/{state_id}` for past states. When the payload of a bid paying the pool was withheld, whether the protocol pays it depends on the total active balance, so the oracle fetches all active validators at the state the protocol decided it on, the last slot of the epoch after the bid's one. go-eth2-client does that by downloading the whole beacon state from that endpoint, which is large: hundreds of MB on mainnet.

A builder payment is credited when its slot is processed and reaches the pool later, as a withdrawal: normally within about two epochs. If one the oracle credited has still not reached the pool four epochs after its slot, the oracle stops with an error naming it. The protocol always pays a payment it owes, so this means the oracle judged that bid wrongly, and it must not publish a root that counts on that ETH. The same stop would also trigger if every execution payload were missing for about two epochs while the chain kept finalizing; getting past that takes a release with a higher `lateBuilderPaymentSlots`.

The oracle knows on which slot each chain forks. At startup it compares that slot with `GLOAS_FORK_EPOCH` from the consensus client's `/eth/v1/config/spec`, and refuses to start if they disagree, or if the client schedules a fork the oracle does not know about. If the client does not schedule it yet, the oracle warns while the fork is ahead, so the client can be upgraded in time.

| Chain | Gloas fork epoch | First Gloas slot | Source |
| ----- | ---------------- | ---------------- | ------ |
| Hoodi | 143616 | 4595712 | [eth-clients/hoodi](https://github.com/eth-clients/hoodi/blob/main/metadata/config.yaml) |
| Mainnet | not scheduled | - | - |

A Gloas slot is processed once the last slot of the epoch after it is finalized, since only then is it known whether its execution payload was included and whether the protocol paid its bid. So an oracle in sync trails finality by about one epoch.

The oracle exposes a REST API documented [here](https://github.com/dappnode/mev-sp-oracle/tree/main/api) that you can use to monitor its health, check your rewards, and calculate your Merkle proofs to claim your rewards. Note that this is optional and [smooth.dappnode.io](smooth.dappnode.io) is provided for convenience, but not needed, since a local hosted oracle can provide the same data.

You can check the sync status. The `oracle_sync_distance_slots` indicates how far the oracle is behind the latest slot it can process, where 0 means totally in sync. Before Gloas that is the latest finalized slot.

```
curl localhost:7300/status
```

You can also get the Merkle proofs of your withdrawal address as follows. They can be submitted directly into the contract using the [claimRewards](https://etherscan.io/address/0xAdFb8D27671F14f297eE94135e266aAFf8752e35#writeProxyContract) call.
```
curl localhost:7300/onchain/proof/0X_YOUR_WITHDRAWAL_ADDRESS
```

The oracle also exposes Prometheus metrics on `--metrics-port`. These are worth an alert:

| Metric | Meaning | Alert |
| ------ | ------- | ----- |
| `oracle_distance_from_settled_slot` | How many slots the oracle has left to process, 0 when in sync. Same number as `oracle_sync_distance_slots` in the API. From Gloas on prefer it to `oracle_distance_from_finalized_slot`, which then stays at about one epoch (33 to 64 slots) for an oracle in sync, since a slot is processed about one epoch after it is finalized. | Growing, or above a few epochs for long |
| `oracle_unexpected_builder_withdrawals_total` | From Gloas on, builder withdrawals to the pool that paid no builder payment the oracle credited. Each one is shared among the eligible validators as a donation, recorded in the state under `builder_withdrawal_donations` and logged as a warning with its slot, block, builder index, amount and withdrawal index. None is expected, a builder exiting with the pool as its execution address would cause one. | `increase(oracle_unexpected_builder_withdrawals_total[1h]) > 0` |
| `oracle_underpaid_bids_total` | From Gloas on, proposals judged good whose bid named the pool and brought it less than the bid promised, or nothing. A bid promises its `value`, which the protocol pays, plus its `execution_payment`, which the builder says its payload will pay and nothing enforces. The proposal stays good, since the proposer is not at fault for a builder that underpays. But a validator can run its own builder and keep its blocks this way, and one block cannot tell the two apart, so each case is logged as a warning with its slot, validator, builder index and the amounts promised and received. | `increase(oracle_underpaid_bids_total[1d]) > 0`, then check whether the same validator or builder repeats it |

The counters start at zero on every restart and count again any slot processed again, so look at the state and the warning logs to see each case.

If someone you trust runs an oracle you can use the `--checkpoint-sync-url=http://ip_address:7300/state` flag. This will get the state from that oracle, and continue syncing from there. Useful to avoid having to sync everything, but requires trust in the endpoint provider.

## Tests

Note that some files used for testing are bigger than what Github allows, so you may have to fetch it with `git lfs`.
```
git lfs checkout
go test ./... -v
```

## License

[GNU General Public License v3.0](https://github.com/dappnode/mev-sp-oracle/blob/main/LICENSE)

## Legal Disclaimer
[Terms Of Service](https://github.com/dappnode/mev-sp-oracle/blob/main/TERMS_OF_SERVICE.md)
