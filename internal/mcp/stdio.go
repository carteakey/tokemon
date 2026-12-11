package mcp

import (
	"bufio"
	"bytes"
	"context"
	"io"
)

// ServeStdio serves srv over newline-delimited JSON-RPC on in/out, the
// stdio transport MCP clients use for local subprocess servers. One complete
// JSON-RPC message per line; notifications produce no output line. Empty
// lines are ignored. Serving ends at EOF or when ctx is done between lines.
func ServeStdio(ctx context.Context, srv *Server, in io.Reader, out io.Writer) error {
	reader := bufio.NewReader(in)
	writer := bufio.NewWriter(out)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		line, err := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			resp, handleErr := srv.HandleMessage(ctx, line)
			if handleErr != nil {
				return handleErr
			}
			if len(bytes.TrimSpace(resp)) > 0 {
				if _, writeErr := writer.Write(resp); writeErr != nil {
					return writeErr
				}
				if err := writer.WriteByte('\n'); err != nil {
					return err
				}
				if flushErr := writer.Flush(); flushErr != nil {
					return flushErr
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}
