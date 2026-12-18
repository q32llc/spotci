package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"

	"cloud.google.com/go/datastore"
	"github.com/q32llc/spotci/internal/contract"
)

// DatastoreReader uses the caller's own Google credentials and performs an
// exact key lookup in the selected project's installation pool. It never
// scans jobs, logs, secret stores, or worker metadata.
type DatastoreReader struct{}

func (DatastoreReader) ReadJob(ctx context.Context, scope Scope) (contract.Job, error) {
	var job contract.Job
	client, err := datastore.NewClient(ctx, scope.Project)
	if err != nil {
		return job, errors.New("could not connect to selected project's datastore")
	}
	defer client.Close()
	parent := datastore.NameKey("SpotCIPool", scope.Pool, nil)
	key := datastore.NameKey("SpotCIJob", strconv.FormatInt(scope.JobID, 10), parent)
	var record struct {
		Data []byte `datastore:",noindex"`
	}
	if err = client.Get(ctx, key, &record); err != nil {
		return job, errors.New("selected diagnostic job is unavailable in datastore")
	}
	if err = json.Unmarshal(record.Data, &job); err != nil {
		return job, errors.New("selected diagnostic job record is invalid")
	}
	return job, nil
}
