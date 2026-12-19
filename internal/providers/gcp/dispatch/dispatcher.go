package dispatch

import (
	"context"
	"fmt"
	"net/http"

	"github.com/q32llc/spotci/internal/providers/gcp/internal/jsonhttp"
)

type Dispatcher struct {
	http                                       *http.Client
	project, region, queue, controller, taskSA string
}

func New(client *http.Client, project, region, queue, controller, taskSA string) *Dispatcher {
	return &Dispatcher{http: client, project: project, region: region, queue: queue, controller: controller, taskSA: taskSA}
}

func (g *Dispatcher) Dispatch(ctx context.Context) error {
	url := fmt.Sprintf("https://cloudtasks.googleapis.com/v2/projects/%s/locations/%s/queues/%s/tasks", g.project, g.region, g.queue)
	body := map[string]any{"task": map[string]any{"httpRequest": map[string]any{"httpMethod": "POST", "url": g.controller + "/reconcile", "oidcToken": map[string]string{"serviceAccountEmail": g.taskSA, "audience": g.controller}}}}
	return jsonhttp.Request(ctx, g.http, http.MethodPost, url, body, nil)
}
