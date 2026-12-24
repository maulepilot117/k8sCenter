package ai

import (
	"context"

	"github.com/kubecenter/kubecenter/internal/ai/contract"
	"github.com/kubecenter/kubecenter/internal/auth"
)

type Transfers interface {
	Preview(context.Context, *auth.User, string, string) (contract.TransferPreview, error)
	Approve(context.Context, *auth.User, contract.TransferPreview, string, [32]byte) (contract.Consent, error)
	Stop(context.Context, *auth.User, string, string, string) error
}
