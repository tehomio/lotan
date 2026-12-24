package hubserver

import (
	"context"
	"errors"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
)

// leaseErrStore is a hub store whose lease lookups fail, as an unreachable
// database would.
type leaseErrStore struct{ hubstore.Store }

func (leaseErrStore) GetLease(context.Context, string) (hubstore.Lease, error) {
	return hubstore.Lease{}, errors.New("lease store unavailable")
}

// digestReply answers a PaneDigest request with one pane digest (run "run-1")
// and anything else as unsupported.
func digestReply(req *hubpb.Request) *hubpb.Reply {
	if req.GetPaneDigest() != nil {
		return &hubpb.Reply{Result: &hubpb.Reply_PaneDigest{PaneDigest: &hubpb.PaneDigestResponse{
			Panes: []*hubpb.PaneScreenDigest{{RunId: "run-1"}},
		}}}
	}
	return &hubpb.Reply{Result: &hubpb.Reply_Error{Error: &hubpb.ReplyError{Code: hubpb.ErrorCode_ERROR_CODE_UNSUPPORTED, Message: "unsupported"}}}
}
