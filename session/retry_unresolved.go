package session

import (
	"context"
	"errors"
	protocolrpc "github.com/invisi-labs/invisi-sdk-go/rpc"
	creditsession "github.com/invisi-labs/invisi-sdk-go/session/credit"
	"github.com/invisi-labs/invisi-sdk-go/wallet"
)

type RetryUnresolvedOptions struct{ Offline bool }

func (s *WalletSession) RetryUnresolved(ctx context.Context, d wallet.DeliveryDecryptor, options ...RetryUnresolvedOptions) (int, error) {
	if len(options) > 1 {
		return 0, errors.New("at most one retry options value required")
	}
	offline := len(options) == 1 && options[0].Offline
	if d == nil {
		return 0, errors.New("App delivery decryptor required")
	}
	select {
	case s.refreshGate <- struct{}{}:
		defer func() { <-s.refreshGate }()
	case <-ctx.Done():
		return 0, ctx.Err()
	}
	state, e := s.fencedSnapshot(ctx)
	if e != nil {
		return 0, e
	}
	if state.Invalidated {
		return 0, errors.New("wallet requires reset scan")
	}
	resolved := 0
	for id := range state.Scan.Unresolved {
		before, e := s.fencedSnapshot(ctx)
		if e != nil {
			return resolved, e
		}
		if before.Invalidated || before.Scan.ResetRevision != state.Scan.ResetRevision || before.Scan.Generation != state.Scan.Generation {
			return resolved, errors.New("wallet changed during delivery retry")
		}
		u, ok := before.Scan.Unresolved[id]
		if !ok {
			continue
		}
		next, e := CloneState(before)
		if e != nil {
			return resolved, e
		}
		var head *protocolrpc.CanonicalBlock
		if !offline {
			head, e = s.historyHead(ctx)
			if e != nil {
				return resolved, e
			}
			if head.Number < u.Anchor.Number {
				return resolved, errors.New("retry anchor ahead of chain head")
			}
			if e = s.canonical(ctx, u.Anchor); e != nil {
				return resolved, e
			}
		}
		base := s.deliveryResolver(ctx, d)
		stillUnresolved := false
		resolver := func(m wallet.Method, p wallet.DecryptParams) (any, error) {
			if walletFingerprint(m, p) != id {
				return nil, wallet.ErrNotRecipient
			}
			value, e := base(m, p)
			if e == nil && offline && !u.Transaction.PositionValidated {
				return nil, ErrOnlineMembershipRequired
			}
			if errors.Is(e, wallet.ErrAuthenticationFailed) {
				stillUnresolved = true
				return nil, wallet.ErrNotRecipient
			}
			return value, e
		}
		ns, cs, _, e := s.readPublicTransaction(ctx, u.Transaction, u.Anchor, head, resolver)
		if e != nil {
			return resolved, e
		}
		if stillUnresolved {
			continue
		}
		for _, n := range ns {
			old := next.Notes[n.Commitment]
			n.ReservedBy = old.ReservedBy
			next.Notes[n.Commitment] = n
		}
		for _, c := range cs {
			k := creditsession.GrantKey(c.Commitment, c.Role)
			old := next.PostpaidCredit.Grants[k]
			c.ReservedBy = old.ReservedBy
			c = c.MergeGrantStatusFrom(next.PostpaidCredit.Grants)
			c.Consumed = c.Consumed || old.Consumed
			next.PostpaidCredit.Grants[k] = c
		}
		if !offline {
			if e = s.checkKnownState(ctx, &next, *head); e != nil {
				return resolved, e
			}
			// 验证解密来源与状态查询仍属于同一规范链。
			if e = s.canonical(ctx, u.Anchor); e != nil {
				return resolved, e
			}
		}
		if e = restorePaymentReservations(&next); e != nil {
			return resolved, e
		}
		delete(next.Scan.Unresolved, id)
		if u.Method == wallet.DecryptCredit && len(cs) > 0 {
			target := u.Anchor.Number
			if next.Scan.Compact {
				target = compactReplayThrough(&next.Scan, target)
			} else if next.Scan.IndexedHead != nil && next.Scan.IndexedHead.Number > target {
				target = next.Scan.IndexedHead.Number
			}
			scheduleCreditReplay(&next.Scan, u.Transaction.block().Number, target)
		}
		if e = s.commitPrivateBatch(ctx, next.Scan.Generation, before.Revision, next); e != nil {
			return resolved, e
		}
		resolved++
	}
	return resolved, nil
}
