package daemon

import (
	"context"
	"errors"

	"github.com/joshsymonds/savecraft-client/internal/pluginmgr"
	pb "github.com/joshsymonds/savecraft-client/internal/proto/savecraft/v1"
)

// reportPluginFailures uses the existing per-game event as well as a
// summary. Do not forward filesystem, registry or compiler errors.
func (d *Daemon) reportPluginFailures(ctx context.Context, err error) {
	d.health.failure(pb.HealthCategory_HEALTH_CATEGORY_PLUGIN)
	var failed *pluginmgr.UpdateError
	message := "plugin update check failed"
	if errors.As(err, &failed) {
		message = failed.Error()
		for _, game := range failed.FailedGames() {
			d.sendMessage(ctx, &pb.Message{Payload: &pb.Message_PluginDownloadFailed{
				PluginDownloadFailed: &pb.PluginDownloadFailed{GameId: game, Message: "plugin update failed"},
			}})
		}
	}
	d.sendMessage(ctx, &pb.Message{Payload: &pb.Message_PluginUpdateCheckFailed{
		PluginUpdateCheckFailed: &pb.PluginUpdateCheckFailed{Message: message},
	}})
}
