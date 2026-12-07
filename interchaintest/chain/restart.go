package chain

import (
	"context"
	"fmt"

	"github.com/cosmos/interchaintest/v10/chain/cosmos"
	"github.com/cosmos/interchaintest/v10/testutil"
	"go.uber.org/zap"
)

// SkipUpgradesKey is the app.toml key of the upgrade heights a node skips.
// It is the name of the `bzed start --unsafe-skip-upgrades` flag: x/upgrade
// reads the value from the app options, the server's viper, which holds the
// start flags and the keys of app.toml (a flag left unset does not hide the
// app.toml value).
const SkipUpgradesKey = "unsafe-skip-upgrades"

// RestartSkippingUpgrades stops every node of c, sets SkipUpgradesKey in
// each node's app.toml to heights and starts the nodes again on the same
// image. This is the skip-height restart of a chain halted by an upgrade plan
// at one of heights, done by every validator. With no heights the list is
// emptied: the next start skips nothing, as when an operator removes the
// flag again.
func RestartSkippingUpgrades(ctx context.Context, c *cosmos.CosmosChain, heights ...int64) error {
	if err := c.StopAllNodes(ctx); err != nil {
		return fmt.Errorf("stop nodes: %w", err)
	}
	skip := append([]int64{}, heights...)
	for _, n := range c.Nodes() {
		if err := testutil.ModifyTomlConfigFile(ctx, zap.NewNop(), n.DockerClient, n.TestName, n.VolumeName,
			"config/app.toml", testutil.Toml{SkipUpgradesKey: skip}); err != nil {
			return fmt.Errorf("set %s on %s: %w", SkipUpgradesKey, n.Name(), err)
		}
	}
	if err := c.StartAllNodes(ctx); err != nil {
		return fmt.Errorf("start nodes: %w", err)
	}
	return nil
}
