package main

import (
	"bufio"
	"context"
	"encoding/json"

	"github.com/q32llc/spotci/internal/mcp"
	"io"

	"github.com/q32llc/spotci/internal/jobclient"
)

func serveMCP(in io.Reader, out io.Writer, api *jobclient.Client) error {
	scan := bufio.NewScanner(in)
	scan.Buffer(make([]byte, 4096), 1<<20)
	enc := json.NewEncoder(out)
	for scan.Scan() {
		var req mcp.Request
		if err := json.Unmarshal(scan.Bytes(), &req); err != nil {
			if err = enc.Encode(mcp.Response{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &mcp.RPCError{-32700, "Parse error"}}); err != nil {
				return err
			}
			continue
		}
		if len(req.ID) == 0 {
			continue
		} // Protocol notifications are not answered.
		res := mcp.Dispatch(context.Background(), req, api)
		if err := enc.Encode(res); err != nil {
			return err
		}
	}
	return scan.Err()
}
