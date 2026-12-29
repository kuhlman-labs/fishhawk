package receiptcutover

import (
	"context"
	"time"
)

// All inputs belong to one invocation. Never retain the verifier or DSN.
type receiptObsSetup struct {
	record           reservation
	intended         attempt
	issuer, observer string
	owner            sessionIdentity
	started          time.Time
	clock            receiptObsClock
	lifetime         time.Duration
	dsn              string
	verifier         ownerVerifier
	factory          receiptObsFactory
}

type receiptObsHeldEvidence struct {
	grant                       receiptObsGrant
	firstUpper, confirmingLower time.Duration
	confirmed                   bool
}

// Zero durations are possible. Presence is explicit and independent of
// any comparison with the authorized limits.
type receiptObsEvidence struct {
	binding           receiptObsBinding
	held              receiptObsHeldEvidence
	readback          receiptObsReadback
	releaseUpper      time.Duration
	released, pending bool
}

type receiptObsTerminal struct {
	result   result
	inserted time.Time // optional database instant from the installation
}

// Single caller, sequential use. The only repeatable finish is a complete
// pending check with the original terminal inputs on this same session.
type receiptObserver struct {
	session                    *receiptObsSession
	binding                    receiptObsBinding
	held                       receiptObsHeldEvidence
	broken, gone, failed, done bool
	pending                    *receiptObsTerminal
}

func openReceiptObserver(ctx context.Context, in receiptObsSetup) (*receiptObserver, error) {
	b, ok := receiptObsBind(in.record, in.intended, in.issuer, in.observer, in.owner, in.started)
	if !ok {
		return nil, receiptObsFailure(nil)
	}
	timeline, ok := receiptObsNewTimeline(in.started, in.clock)
	if !ok {
		return nil, receiptObsFailure(nil)
	}
	s, err := in.factory.receiptObsOpen(ctx, in.lifetime, in.dsn, b, timeline, in.verifier)
	if err != nil {
		return nil, err
	}
	return &receiptObserver{session: s, binding: b}, nil
}

func (o *receiptObserver) receiptObsCheck() (receiptObsCheck, error) {
	c, err := o.session.receiptObsCheck()
	if err != nil || (o.gone && !c.exited) {
		return receiptObsCheck{}, receiptObsFailure(err)
	}
	o.gone = c.exited || c.departed
	o.receiptObsRecord(c)
	return c, nil
}

// The upper includes the first drain. Confirmation starts before the
// first activity read, even when its reply arrives much later. A broken
// chain cannot restart or erase a previously confirmed interval.
func sampleReceiptObserver(o *receiptObserver) error {
	if o.done || o.failed || o.pending != nil {
		return receiptObsFailure(nil)
	}
	_, err := o.receiptObsCheck()
	if err != nil {
		o.failed = true
		return err
	}
	return nil
}

func (o *receiptObserver) receiptObsRecord(c receiptObsCheck) {
	switch {
	case o.broken:
		return
	case o.held.grant == (receiptObsGrant{}):
		// Acquisition may still be in progress. Pin only the first grant.
		if c.grant == (receiptObsGrant{}) {
			return
		}
		o.held = receiptObsHeldEvidence{grant: c.grant, firstUpper: c.interval.after.upper}
	case o.held.grant.receiptObsContinuous(c.grant):
		o.held.confirmingLower = c.interval.before.lower
		o.held.confirmed = true
	default:
		o.broken = true
	}
}

func (c receiptObsCheck) receiptObsClear() bool {
	return c.exited && c.outstanding == 0
}

// Keep the driver result separate. In particular a matching publication
// after an unknown result supplies measurements only. Never infer abort
// from absence or assign a release time to a confirmed abort.
func finishReceiptObserver(o *receiptObserver, intended receiptObsBinding, terminal receiptObsTerminal) receiptObsEvidence {
	if o.done {
		return receiptObsEvidence{}
	}
	o.done = true
	r := terminal.result
	if !o.binding.receiptObsMatches(intended, r) ||
		(o.pending != nil && *o.pending != terminal) {
		return receiptObsEvidence{}
	}
	switch r.Outcome {
	case committed, unknown, aborted:
	default:
		return receiptObsEvidence{}
	}

	ev := receiptObsEvidence{binding: o.binding, held: o.held, readback: receiptObsReadback{status: receiptObsUnavailable}}
	if o.failed {
		return ev
	}
	first, err := o.receiptObsCheck()
	if err != nil {
		return ev
	}
	ev.held = o.held
	if !first.receiptObsClear() {
		o.pending = &terminal
		o.done = false
		ev.pending = true
		return ev
	}

	ev.readback = o.session.receiptObsReadback(o.binding, terminal.inserted, o.held.grant.xid)
	if ev.readback.status == receiptObsUnavailable {
		return ev
	}
	last, err := o.session.receiptObsCheck()
	ev.receiptObsRelease(r.Outcome, last, err)
	return ev
}

func (ev *receiptObsEvidence) receiptObsRelease(out outcome, last receiptObsCheck, err error) {
	if err == nil && last.receiptObsClear() && ev.readback.status == receiptObsMatched && out != aborted {
		ev.releaseUpper = last.interval.after.upper
		ev.released = true
	}
}

func closeReceiptObserver(o *receiptObserver) error {
	o.done = true
	return o.session.receiptObsClose()
}
