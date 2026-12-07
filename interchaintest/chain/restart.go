package chain

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/cosmos/interchaintest/v10/chain/cosmos"
)

const (
	// SkipUpgradesFlag is the `bzed start` flag of the upgrade heights a node
	// skips, the one the chain halt runbook gives validators.
	SkipUpgradesFlag = "--unsafe-skip-upgrades"

	// the start arguments of an idle WithSkipUpgradesSlot: the default log
	// level, so the start command is the usual one
	skipSlotIdleFlag  = "--log_level"
	skipSlotIdleValue = "info"
)

// RestartSkippingUpgrades stops every node of c and starts it again on the
// same image with `--unsafe-skip-upgrades <heights>` (comma-separated) on the
// command line: the skip-height restart of a chain halted by an upgrade plan
// at one of heights, done by every validator. With no heights the flag is
// removed again, as the runbook asks for the next restart. The chain must be
// started WithSkipUpgradesSlot.
//
// interchaintest builds each node's command from the chain config's
// AdditionalStartArgs when it recreates the container, and offers no setter
// for them. Config() returns a copy of the config that shares the slice, so
// the slot reserved at build time is rewritten in place; the function checks
// that the chain sees the new arguments before restarting.
func RestartSkippingUpgrades(ctx context.Context, c *cosmos.CosmosChain, heights ...int64) error {
	args := c.Config().AdditionalStartArgs
	i := slices.Index(args, skipSlotIdleFlag)
	if i < 0 {
		i = slices.Index(args, SkipUpgradesFlag)
	}
	if i < 0 || i+1 >= len(args) {
		return fmt.Errorf("no skip-upgrades slot in the start args %v: start the chain WithSkipUpgradesSlot", args)
	}

	flag, value := skipSlotIdleFlag, skipSlotIdleValue
	if len(heights) > 0 {
		hs := make([]string, len(heights))
		for j, h := range heights {
			hs[j] = strconv.FormatInt(h, 10)
		}
		flag, value = SkipUpgradesFlag, strings.Join(hs, ",")
	}
	args[i], args[i+1] = flag, value
	if got := c.Config().AdditionalStartArgs; got[i] != flag || got[i+1] != value {
		return fmt.Errorf("the chain does not see the new start args: %v", got)
	}

	if err := c.StopAllNodes(ctx); err != nil {
		return fmt.Errorf("stop nodes: %w", err)
	}
	if err := c.StartAllNodes(ctx); err != nil {
		return fmt.Errorf("start nodes with %s %s: %w", flag, value, err)
	}
	return nil
}
