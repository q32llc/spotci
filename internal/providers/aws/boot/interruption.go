package boot

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"time"

	"github.com/aws/aws-sdk-go-v2/feature/ec2/imds"
	smithyhttp "github.com/aws/smithy-go/transport/http"
)

// EC2 advises polling the interruption endpoint every five seconds. Missing
// notices and metadata transport failures do not establish that an instance is
// lost; the controller independently reconciles the instance inventory.
func (d *Driver) WatchInterruption(ctx context.Context, interrupt func()) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		if d.interruptionPending(ctx) {
			interrupt()
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (d *Driver) interruptionPending(ctx context.Context) bool {
	result, err := d.metadata.GetMetadata(ctx, &imds.GetMetadataInput{Path: "spot/instance-action"})
	if err != nil {
		var response *smithyhttp.ResponseError
		if ctx.Err() == nil && (!errors.As(err, &response) || response.HTTPStatusCode() != http.StatusNotFound) {
			log.Printf("worker interruption notice unavailable: %v", err)
		}
		return false
	}
	defer result.Content.Close()
	var notice struct {
		Action string `json:"action"`
		Time   string `json:"time"`
	}
	if err := json.NewDecoder(result.Content).Decode(&notice); err != nil {
		return false
	}
	switch notice.Action {
	case "terminate", "stop", "hibernate":
		return true
	}
	return false
}
