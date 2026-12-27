/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package fencing

// The claim release executor carries out approved claim_release requests
// (development builds with the fencing authority and the network claims
// store only). A claim_release names Orphaned NetworkAddressClaims of one
// host binding of one VirtualMachine that is gone (force-deleted, or deleted
// with orphan-on-delete after its claims were sent): their addresses stay
// taken because the previous VM may still run on its host. The request is
// authorised as every recovery request is (the requester's verb on
// providers/fencing, the seal, the recovery policy and its continuity, a
// distinct approver), and is consumed in the target Provider's authority log
// like a host action (request_consumed, with the requester's and approvers'
// identity digests).
//
// The only proof accepted is the claims' binding host's own fresh, signed
// statement that the VM's placement of that binding is DELETED (its VM
// tombstone, written only by a completed Delete of that placement and never
// re-created by a store rollback): the same proof a plain Delete releases
// claims on (netclaim.ProofVMDeleted). It must be a verified, READY answer
// signed by the host the claims name, under its current enrolment (and, for
// a host the host ledger drives, in the ledger's adopted session), to a
// request made after the claims were read Orphaned, naming the claims' VM
// uid and binding, and at most ClaimProofMaxAge old when the claims are
// released. Host fencing or isolation is not accepted as proof: nothing in
// the fencing authority today proves that a host's running VMs left the
// network (a revoked or quarantined host keeps running its VMs), so a claim
// whose placement the host does not sign DELETED stays Orphaned.
//
// Order, the authority log first:
//
//  1. Approved: every named claim is read uncached and must exist with its
//     uid, match its key, name the request's VM uid and binding (whose host
//     is the request's one host, a Host of the target Provider), and be
//     Orphaned (anything else is refused with the reason); the owner VM
//     must be gone; the claims admission policy must be verified; and a
//     proof must be had now. Only then is the request consumed.
//  2. Executing: the claims are read again, the policy verified and a proof
//     asked for again; the per-host host_action record (claim_release: the
//     host, the enrolment that signed the proof, the VM uid, the binding,
//     every claim name, the proof kind and the signed answer's digest) is
//     appended to the log before any claim is touched.
//  3. Each claim is released through the claim lifecycle
//     (netclaim.Store.ReleaseOrphaned: Released with the read's
//     resourceVersion, delete with uid and resourceVersion preconditions,
//     finalize). The claim's name is the lock on the address: until its
//     claim is gone, any other VM's create of it answers AlreadyExists.
//  4. The finished record ends the request (Completed); a claim found not
//     releasable, or no proof by the request's notAfter, ends it Failed
//     (the claims not yet released stay Orphaned).
//
// After a restart nothing is trusted from status: the consumption, the
// record and the finished record are read from the log, the claims from the
// API server, and a fresh proof is asked for again before any claim that is
// still Orphaned is released.

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	infrav1alpha1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1alpha1"
	infrav1beta1 "github.com/projectbeskar/virtrigaud/api/infra.virtrigaud.io/v1beta1"
	"github.com/projectbeskar/virtrigaud/internal/netclaim"
	providerv1 "github.com/projectbeskar/virtrigaud/proto/rpc/provider/v1"
)

// HostActionClaimRelease releases Orphaned network address claims of one VM
// placement on its host's signed proof, as a host action record names it.
const HostActionClaimRelease = "claim_release"

// ClaimProofPlacementDeleted is the one claim release proof: the claims'
// host signed the VM's placement of the claims' binding DELETED.
const ClaimProofPlacementDeleted = "placement_deleted"

// ClaimProofMaxAge bounds how old a proof may be when claims are released on
// it.
const ClaimProofMaxAge = 2 * time.Minute

// claimReleaseRequeue is how soon a claim_release waiting for a proof is
// evaluated again.
const claimReleaseRequeue = 30 * time.Second

// Claim release reasons (the Execution condition).
const (
	// ReasonClaimProofMissing: no verified, fresh proof bound to the claims'
	// placement is had now; nothing is released.
	ReasonClaimProofMissing = "ClaimProofMissing"
	// ReasonClaimNotReleasable: a named claim is not one the request may
	// release (refused, or the request failed).
	ReasonClaimNotReleasable = "ClaimNotReleasable"
	// ReasonClaimPolicyUnverified: the claims admission policy is not
	// verified; no claim is changed.
	ReasonClaimPolicyUnverified = "ClaimPolicyUnverified"
)

// ClaimReleaseRecord is the content of a claim release's per-host record.
type ClaimReleaseRecord struct {
	// VMUID is the claims' owner VirtualMachine uid.
	VMUID string
	// BindingID is the claims' 16-byte binding.
	BindingID []byte
	// Claims are the claim names, ascending and distinct.
	Claims []string
	// Proof is the proof kind (ClaimProofPlacementDeleted).
	Proof string
	// AnswerDigest is the SHA-256 (32 bytes) of the signed answer.
	AnswerDigest []byte
	// EnrolmentID is, on the finished record of a completed release only,
	// the 16-byte enrolment that signed the proof (a per-host record names
	// it as its own enrolment).
	EnrolmentID []byte
}

// maxClaimNameLen bounds a claim name in a record (a Kubernetes name).
const maxClaimNameLen = 253

// check refuses a malformed claim release record.
func (c *ClaimReleaseRecord) check() error {
	switch {
	case c.VMUID == "" || len(c.VMUID) > maxOperationVMUID:
		return errors.New("no VM uid")
	case len(c.BindingID) != recordIDLen:
		return errors.New("no 16-byte binding")
	case len(c.Claims) == 0 || len(c.Claims) > infrav1alpha1.MaxClaimReleaseClaims:
		return errors.New("not 1 to 64 claims")
	case c.Proof != ClaimProofPlacementDeleted:
		return fmt.Errorf("the unknown proof %q", c.Proof)
	case len(c.AnswerDigest) != 32:
		return errors.New("no 32-byte answer digest")
	case len(c.EnrolmentID) != 0 && len(c.EnrolmentID) != recordIDLen:
		return errors.New("an enrolment that is not 16 bytes")
	}
	for i, n := range c.Claims {
		if n == "" || len(n) > maxClaimNameLen || (i > 0 && c.Claims[i-1] >= n) {
			return errors.New("claim names that are not distinct and ascending")
		}
	}
	return nil
}

// DeepCopy returns a copy of c (nil for nil).
func (c *ClaimReleaseRecord) DeepCopy() *ClaimReleaseRecord {
	if c == nil {
		return nil
	}
	return &ClaimReleaseRecord{VMUID: c.VMUID, BindingID: bytes.Clone(c.BindingID), Claims: slices.Clone(c.Claims), Proof: c.Proof,
		AnswerDigest: bytes.Clone(c.AnswerDigest), EnrolmentID: bytes.Clone(c.EnrolmentID)}
}

// Equal reports whether c and o are the same claim release.
func (c ClaimReleaseRecord) Equal(o ClaimReleaseRecord) bool {
	return c.VMUID == o.VMUID && bytes.Equal(c.BindingID, o.BindingID) && slices.Equal(c.Claims, o.Claims) && c.Proof == o.Proof &&
		bytes.Equal(c.AnswerDigest, o.AnswerDigest) && bytes.Equal(c.EnrolmentID, o.EnrolmentID)
}

// ClaimPlacementQuery asks a host about one VM placement.
type ClaimPlacementQuery struct {
	// Provider is the target Provider.
	Provider ProviderRef
	// HostID is the claims' binding host.
	HostID string
	// VMUID, VMNamespace and VMName are the claims' owner.
	VMUID, VMNamespace, VMName string
	// BindingID is the claims' 16-byte binding.
	BindingID []byte
}

// ClaimPlacementAnswer is what a host signed about one VM placement, as the
// manager verified it.
type ClaimPlacementAnswer struct {
	// Verified is set only for an answer that verified (signature, signer
	// host and its current enrolment, nonce, store continuity, the host
	// ledger's session where it applies) from a READY agent.
	Verified bool
	// HostID is the host that signed it.
	HostID string
	// EnrolmentID is the 16-byte enrolment that signed it.
	EnrolmentID []byte
	// VMUID and BindingID are the placement the answer is about.
	VMUID     string
	BindingID []byte
	// Presence is what the host signed about the placement.
	Presence providerv1.VMPresence
	// AnswerDigest is the SHA-256 of the signed answer.
	AnswerDigest []byte
	// StoreID is the 16-byte operation store the answer's chain position
	// names.
	StoreID []byte
	// DeleteOpID is, for a placement signed DELETED, the op_id of the Delete
	// whose terminal transaction wrote its tombstone; nil otherwise.
	DeleteOpID []byte
	// VerifiedAt is the manager's clock when the answer verified.
	VerifiedAt time.Time
}

// ClaimProver asks hosts for signed answers about VM placements
// (implemented by the manager's host attestation driver).
type ClaimProver interface {
	// PlacementAnswer asks q.HostID, now, about the placement q names. An
	// error (or an answer that is not Verified) is no proof.
	PlacementAnswer(ctx context.Context, q ClaimPlacementQuery) (ClaimPlacementAnswer, error)
}

// ClaimPolicy verifies the claims admission policy (netclaim.PolicyGate).
type ClaimPolicy interface {
	// Verify returns nil only when the policy is installed as expected.
	Verify(ctx context.Context) error
}

// ClaimReleaseExecutor carries out approved claim_release requests (see the
// comment at the top of this file).
type ClaimReleaseExecutor struct {
	// HostActions consumes requests (its authority, APIService settling
	// and evaluation lock). Required.
	HostActions *HostActionExecutor
	// Claims releases claims (uncached reads). Required.
	Claims *netclaim.Store
	// Reader reads Hosts and VirtualMachines uncached. Required.
	Reader client.Reader
	// Policy verifies the claims admission policy. Required.
	Policy ClaimPolicy
	// Prover asks hosts for signed placement answers. Required.
	Prover ClaimProver
	// Now is the wall clock (default time.Now).
	Now func() time.Time
}

// check refuses an incomplete executor.
func (x *ClaimReleaseExecutor) check() error {
	if x.HostActions == nil || x.HostActions.Authority == nil || x.Claims == nil || x.Claims.Client == nil ||
		x.Claims.Reader == nil || x.Reader == nil || x.Policy == nil || x.Prover == nil {
		return errors.New("claim release executor: the host action executor, the claim store, an uncached reader, the claims " +
			"policy gate and a placement prover are required")
	}
	return nil
}

// now reads the clock.
func (x *ClaimReleaseExecutor) now() time.Time {
	if x.Now != nil {
		return x.Now()
	}
	return time.Now()
}

// claimTarget is what a claim_release names.
type claimTarget struct {
	provider ProviderRef
	host     string
	// hostRef is the binding Host's identity every claim must record: the
	// request's namespace and Provider uid.
	hostRef  *infrav1beta1.NetworkClaimHostRef
	ownerUID string
	binding  infrav1beta1.NetworkClaimBinding
	// bindingID is binding.ID decoded.
	bindingID []byte
	// refs are the claims, ascending by name.
	refs []netclaim.OrphanedRef
	// names are their names.
	names []string
}

// claimTargetOf reads fr's target ("" or why it is invalid).
func claimTargetOf(fr *infrav1alpha1.FencingRecoveryRequest) (claimTarget, string) {
	p := fr.Spec.Parameters
	if p == nil || p.ClaimRelease == nil {
		return claimTarget{}, "a claim release names its claims in parameters.claimRelease"
	}
	cr := p.ClaimRelease
	if len(fr.Spec.Hosts) != 1 || fr.Spec.Hosts[0] == "" {
		return claimTarget{}, "a claim release names exactly one host, the claims' binding host"
	}
	bid, err := hex.DecodeString(cr.BindingID)
	if err != nil || len(bid) != recordIDLen || cr.OwnerUID == "" {
		return claimTarget{}, "a claim release names the claims' owner uid and a 32-hex-character binding id"
	}
	if len(cr.Claims) == 0 || len(cr.Claims) > infrav1alpha1.MaxClaimReleaseClaims {
		return claimTarget{}, fmt.Sprintf("a claim release names 1 to %d claims", infrav1alpha1.MaxClaimReleaseClaims)
	}
	t := claimTarget{provider: ProviderRef{Namespace: fr.Namespace, Name: fr.Spec.ProviderRef.Name, UID: fr.Spec.ProviderUID},
		host: fr.Spec.Hosts[0], ownerUID: cr.OwnerUID, bindingID: bid,
		binding: infrav1beta1.NetworkClaimBinding{Host: fr.Spec.Hosts[0], ID: cr.BindingID}}
	if !mutationOff(guardClaimReleaseHostIdentity) {
		// A Host name is unique only per namespace: the claims must record
		// that their Host is this namespace's, of this Provider.
		t.hostRef = &infrav1beta1.NetworkClaimHostRef{Namespace: fr.Namespace, ProviderUID: fr.Spec.ProviderUID}
	}
	for _, c := range cr.Claims {
		t.refs = append(t.refs, netclaim.OrphanedRef{Name: c.Name, UID: c.UID, OwnerUID: cr.OwnerUID, Binding: t.binding,
			HostRef: t.hostRef.DeepCopy()})
	}
	slices.SortFunc(t.refs, func(a, b netclaim.OrphanedRef) int { return strings.Compare(a.Name, b.Name) })
	for i, r := range t.refs {
		if r.Name == "" || r.UID == "" || (i > 0 && t.refs[i-1].Name == r.Name) {
			return claimTarget{}, "a claim release names each claim once, by name and uid"
		}
		t.names = append(t.names, r.Name)
	}
	return t, ""
}

// claimSurvey is one uncached reading of a request's claims.
type claimSurvey struct {
	// held are the Orphaned claims still to release.
	held []netclaim.OrphanedRef
	// released are claims carrying the release mark, to complete.
	released []netclaim.OrphanedRef
	// gone counts the claims already released.
	gone int
	// refusal says why a claim may not be released ("" when none); final
	// when no later change makes it releasable.
	refusal string
	final   bool
	// owner is the claims' owner namespace and name (from their specs).
	ownerNamespace, ownerName string
}

// survey reads every claim of t from the API server.
func (x *ClaimReleaseExecutor) survey(ctx context.Context, t claimTarget) (claimSurvey, error) {
	var s claimSurvey
	for _, ref := range t.refs {
		c, st, why, err := x.Claims.InspectOrphaned(ctx, ref)
		if err != nil {
			return claimSurvey{}, err
		}
		if c != nil {
			o := c.Spec.Owner
			if s.ownerName == "" {
				s.ownerNamespace, s.ownerName = o.Namespace, o.Name
			} else if (o.Namespace != s.ownerNamespace || o.Name != s.ownerName) && s.refusal == "" {
				s.refusal, s.final = fmt.Sprintf("claim %s names another owner VirtualMachine than the request's other claims", ref.Name), true
			}
		}
		switch st {
		case netclaim.OrphanedGone:
			s.gone++
		case netclaim.OrphanedReleased:
			s.released = append(s.released, ref)
		case netclaim.OrphanedHeld:
			s.held = append(s.held, ref)
		case netclaim.OrphanedMismatch:
			if mutationOff(guardClaimReleaseOrphanedOnly) && c != nil && c.DeletionTimestamp.IsZero() {
				// The mutant takes a claim in any other phase as Orphaned.
				s.held = append(s.held, ref)
				continue
			}
			if s.refusal != "" {
				continue
			}
			s.refusal, s.final = why, true
			if c.DeletionTimestamp.IsZero() && c.Spec.Owner.UID == ref.OwnerUID && c.Spec.Owner.Binding == ref.Binding &&
				(ref.HostRef == nil || (c.Spec.Owner.HostRef != nil && *c.Spec.Owner.HostRef == *ref.HostRef)) {
				// Not Orphaned yet (its owner may still be going away).
				s.final = false
			}
		}
	}
	return s, nil
}

// ownerGone reports why the claims' owner VirtualMachine is not gone (""
// when it is: no object of its namespace and name, or one with another uid).
func (x *ClaimReleaseExecutor) ownerGone(ctx context.Context, t claimTarget, s claimSurvey) (string, error) {
	if s.ownerName == "" || mutationOff(guardClaimReleaseOwnerGone) {
		return "", nil
	}
	vm := &infrav1beta1.VirtualMachine{}
	err := x.Reader.Get(ctx, types.NamespacedName{Namespace: s.ownerNamespace, Name: s.ownerName}, vm)
	switch {
	case apierrors.IsNotFound(err):
		return "", nil
	case err != nil:
		return "", fmt.Errorf("read the claims' owner VirtualMachine: %w", err)
	case string(vm.UID) == t.ownerUID:
		return "the claims' owner VirtualMachine still exists; its own reconcile releases its claims", nil
	}
	return "", nil
}

// hostOfProvider says why t's host is not a Host of the target Provider (""
// when it is; final when no later change makes it one).
func (x *ClaimReleaseExecutor) hostOfProvider(ctx context.Context, fr *infrav1alpha1.FencingRecoveryRequest, t claimTarget) (string,
	bool, error) {
	host := &infrav1beta1.Host{}
	if err := x.Reader.Get(ctx, types.NamespacedName{Namespace: fr.Namespace, Name: t.host}, host); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("Host %s/%s does not exist", fr.Namespace, t.host), true, nil
		}
		return "", false, fmt.Errorf("read Host %s/%s: %w", fr.Namespace, t.host, err)
	}
	if host.Spec.ProviderRef.Name != fr.Spec.ProviderRef.Name && !mutationOff(guardClaimReleaseHostOfProvider) {
		return fmt.Sprintf("Host %s/%s belongs to another Provider", fr.Namespace, t.host), true, nil
	}
	// The Provider of that name must be the request's by uid (a Provider
	// deleted and re-created under the name is another one).
	prov := &infrav1beta1.Provider{}
	if err := x.Reader.Get(ctx, types.NamespacedName{Namespace: fr.Namespace, Name: fr.Spec.ProviderRef.Name}, prov); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("Provider %s/%s does not exist", fr.Namespace, fr.Spec.ProviderRef.Name), true, nil
		}
		return "", false, fmt.Errorf("read Provider %s/%s: %w", fr.Namespace, fr.Spec.ProviderRef.Name, err)
	}
	if string(prov.UID) != fr.Spec.ProviderUID && !mutationOff(guardClaimReleaseHostOfProvider) {
		return fmt.Sprintf("Provider %s/%s is not the one the request names (uid)", fr.Namespace, fr.Spec.ProviderRef.Name), true, nil
	}
	return "", false, nil
}

// claimProofWayOut says what gets a DELETED answer about a placement its host
// signs p ("" when that is not known).
func claimProofWayOut(p providerv1.VMPresence) string {
	switch p {
	case providerv1.VMPresence_VM_PRESENCE_PRESENT, providerv1.VMPresence_VM_PRESENCE_CREATING:
		return ". File a placement_delete for it, once the VirtualMachine object is gone (docs/fencing-recovery-requests.md, " +
			"Placements of a gone VirtualMachine): when it is Completed, the host signs DELETED"
	case providerv1.VMPresence_VM_PRESENCE_NO_RECORD, providerv1.VMPresence_VM_PRESENCE_OTHER_BINDING:
		return ", and it records no such placement that a placement_delete could delete, so these claims stay Orphaned " +
			"(docs/network-address-claims.md, Known limitations)"
	}
	return ""
}

// judgeClaimProof says why a is not a proof for t's claims ("" when it is):
// a verified answer signed by t's host, about t's VM uid and binding, that
// the placement is DELETED, to a request made at or after readAt (when the
// claims were read Orphaned), at most ClaimProofMaxAge old at now, naming
// its enrolment and answer digest.
func judgeClaimProof(a ClaimPlacementAnswer, t claimTarget, readAt, now time.Time) string {
	switch {
	case !a.Verified:
		return "no verified signed answer of the claims' host about their placement"
	case a.HostID != t.host && !mutationOff(guardClaimProofHost):
		return "the signed answer is not from the claims' binding host"
	case (a.VMUID != t.ownerUID || !bytes.Equal(a.BindingID, t.bindingID)) && !mutationOff(guardClaimProofBinding):
		return "the signed answer is about another VM or binding than the claims'"
	case a.Presence != providerv1.VMPresence_VM_PRESENCE_DELETED && !mutationOff(guardClaimProofDeleted):
		return fmt.Sprintf("the claims' host signs the placement %s, not DELETED: the previous VM may still use the addresses; "+
			"the host signs DELETED only for a placement it completed a Delete of", strings.TrimPrefix(a.Presence.String(),
			"VM_PRESENCE_")) + claimProofWayOut(a.Presence)
	case a.VerifiedAt.Before(readAt) && !mutationOff(guardClaimProofAfterRead):
		return "the signed answer predates this reading of the claims"
	case now.Sub(a.VerifiedAt) > ClaimProofMaxAge && !mutationOff(guardClaimProofFresh):
		return fmt.Sprintf("the signed answer is older than %s", ClaimProofMaxAge)
	case len(a.EnrolmentID) != recordIDLen || len(a.AnswerDigest) != 32:
		return "the signed answer names no enrolment or digest"
	}
	return ""
}

// prove asks t's host for a proof now and judges it at the clock ("" and
// the answer, or why there is none).
func (x *ClaimReleaseExecutor) prove(ctx context.Context, t claimTarget, s claimSurvey, readAt time.Time) (ClaimPlacementAnswer, string) {
	a, err := x.Prover.PlacementAnswer(ctx, ClaimPlacementQuery{Provider: t.provider, HostID: t.host, VMUID: t.ownerUID,
		VMNamespace: s.ownerNamespace, VMName: s.ownerName, BindingID: bytes.Clone(t.bindingID)})
	if err != nil {
		return ClaimPlacementAnswer{}, "no signed answer of the claims' host: " + err.Error()
	}
	if why := judgeClaimProof(a, t, readAt, x.now()); why != "" {
		return ClaimPlacementAnswer{}, why
	}
	return a, ""
}

// claimReleasePass is one evaluation of a claim_release request.
type claimReleasePass struct {
	hostActionPass
	t claimTarget
	// used is the proof the claims were last released on (completed
	// requests only).
	used *ClaimReleaseRecord
}

// Run carries the claim_release request fr as far as it can now and returns
// its evaluated status.
func (x *ClaimReleaseExecutor) Run(ctx context.Context, r *RecoveryReconciler, fr *infrav1alpha1.FencingRecoveryRequest) RecoveryEvaluation {
	ha := x.HostActions
	p := &claimReleasePass{hostActionPass: hostActionPass{x: ha, r: r, fr: fr}}
	digest, err := SpecDigest(fr.Spec)
	if err != nil {
		return r.Evaluate(ctx, fr)
	}
	ha.noteAPIService(ctx, r.APIReader)
	hist, err := ha.Authority.RecoveryHistory(ctx, fr.Spec.ProviderUID)
	if err != nil {
		if fr.Status.Phase == infrav1alpha1.PhaseExecuting {
			p.st = *fr.Status.DeepCopy()
			return p.transient(infrav1alpha1.PhaseExecuting, err)
		}
		return r.Evaluate(ctx, fr)
	}
	if hist.Consumed[string(fr.UID)] {
		p.st = *fr.Status.DeepCopy()
		if spec, ok := hist.ConsumedSpec[string(fr.UID)]; ok && spec != digest {
			return p.out(infrav1alpha1.PhaseFailed, metav1.ConditionFalse, ReasonExecutionFailed,
				"the authority log consumed this request with another spec", 0)
		}
		p.st.ObservedGeneration, p.st.SpecDigest = fr.Generation, digest
		completed, finished, err := ha.Authority.HostActionFinished(ctx, fr.Spec.ProviderUID, string(fr.UID))
		switch {
		case err != nil:
			return p.transient(infrav1alpha1.PhaseExecuting, err)
		case finished && completed:
			return p.out(infrav1alpha1.PhaseCompleted, metav1.ConditionTrue, ReasonCompleted,
				"the authority log records that every claim was released", 0)
		case finished:
			return p.out(infrav1alpha1.PhaseFailed, metav1.ConditionFalse, ReasonClaimNotReleasable,
				"the authority log records that the claims were not all released", 0)
		}
		return x.execute(ctx, p, digest)
	}
	ev := r.Evaluate(ctx, fr)
	if ev.Status.Phase != infrav1alpha1.PhaseApproved || ev.Transient != nil {
		return ev
	}
	p.st = ev.Status
	t, invalid := claimTargetOf(fr)
	if invalid != "" {
		return p.out(infrav1alpha1.PhaseRejected, metav1.ConditionFalse, ReasonPreconditionFailed, invalid, 0)
	}
	p.t = t
	if reason, final, err := x.preconditions(ctx, fr, t); err != nil {
		return p.transient(infrav1alpha1.PhaseApproved, err)
	} else if reason != "" {
		if final {
			return p.out(infrav1alpha1.PhaseRejected, metav1.ConditionFalse, ReasonClaimNotReleasable, reason, 0)
		}
		return p.out(infrav1alpha1.PhaseApproved, metav1.ConditionFalse, ReasonClaimNotReleasable, reason, claimReleaseRequeue)
	}
	if err := x.Policy.Verify(ctx); err != nil && !mutationOff(guardClaimReleasePolicy) {
		return p.out(infrav1alpha1.PhaseApproved, metav1.ConditionFalse, ReasonClaimPolicyUnverified,
			"the network claims admission policy is not verified; nothing is consumed or released", claimReleaseRequeue)
	}
	// The claims were read Orphaned just now (preconditions): a proof must
	// come from a request made after that reading.
	readAt := x.now()
	if !mutationOff(guardClaimReleaseProofBeforeConsume) {
		s, err := x.survey(ctx, t)
		if err != nil {
			return p.transient(infrav1alpha1.PhaseApproved, err)
		}
		if _, why := x.prove(ctx, t, s, readAt); why != "" {
			return p.out(infrav1alpha1.PhaseApproved, metav1.ConditionFalse, ReasonClaimProofMissing,
				"nothing is released: "+why, claimReleaseRequeue)
		}
	}
	settle, consumed, cev, err := ha.consume(ctx, r, fr)
	switch {
	case err != nil:
		return p.transient(infrav1alpha1.PhaseApproved, err)
	case settle > 0:
		return p.out(infrav1alpha1.PhaseApproved, metav1.ConditionFalse, ReasonAPIServiceSettling,
			"waiting for the v1alpha1 APIService to stay unchanged for the settle interval", settle)
	case !consumed:
		return cev
	}
	p.st = cev.Status
	return x.execute(ctx, p, digest)
}

// preconditions says why an approved request cannot be consumed now (""
// when it can; final when it never can): the host is a Host of the target
// Provider, every claim is Orphaned and names the request's VM uid and
// binding, and the owner VM is gone.
func (x *ClaimReleaseExecutor) preconditions(ctx context.Context, fr *infrav1alpha1.FencingRecoveryRequest, t claimTarget) (string, bool,
	error) {
	if why, final, err := x.hostOfProvider(ctx, fr, t); err != nil || why != "" {
		return why, final, err
	}
	s, err := x.survey(ctx, t)
	if err != nil {
		return "", false, err
	}
	switch {
	case s.refusal != "":
		return s.refusal, s.final, nil
	case s.gone > 0 || len(s.released) > 0:
		return "a named claim no longer exists or is already released", true, nil
	}
	why, err := x.ownerGone(ctx, t, s)
	return why, false, err
}

// execute carries a consumed request on (see the file comment).
func (x *ClaimReleaseExecutor) execute(ctx context.Context, p *claimReleasePass, digest string) RecoveryEvaluation {
	fr, ha := p.fr, x.HostActions
	log := ctrl.LoggerFrom(ctx)
	t, invalid := claimTargetOf(fr)
	if invalid != "" {
		return x.finish(ctx, p, digest, false, ReasonClaimNotReleasable, invalid)
	}
	p.t = t
	recs, err := ha.Authority.HostActionRecords(ctx, t.provider.UID, string(fr.UID))
	if err != nil {
		return p.transient(infrav1alpha1.PhaseExecuting, err)
	}
	rec, recorded := recs[t.host]
	// used is the proof the claims were last released on, for the finished
	// record: this pass's, or else the per-host record's.
	var used *ClaimReleaseRecord
	if recorded && rec.HostAction.ClaimRelease != nil {
		used = rec.HostAction.ClaimRelease.DeepCopy()
		used.EnrolmentID, _ = hex.DecodeString(rec.EnrolmentID)
	}
	if recorded && (rec.HostAction.ClaimRelease == nil || rec.HostAction.ClaimRelease.VMUID != t.ownerUID ||
		!bytes.Equal(rec.HostAction.ClaimRelease.BindingID, t.bindingID) || !slices.Equal(rec.HostAction.ClaimRelease.Claims, t.names)) {
		return x.finish(ctx, p, digest, false, ReasonExecutionFailed, "the authority log's record of this request names other claims")
	}
	s, err := x.survey(ctx, t)
	if err != nil {
		return p.transient(infrav1alpha1.PhaseExecuting, err)
	}
	if s.refusal != "" {
		return x.finish(ctx, p, digest, false, ReasonClaimNotReleasable, s.refusal+"; the claims not yet released stay Orphaned")
	}
	if len(s.held) > 0 || len(s.released) > 0 {
		if err := x.Policy.Verify(ctx); err != nil && !mutationOff(guardClaimReleasePolicy) {
			return x.pending(p, ReasonClaimPolicyUnverified, "the network claims admission policy is not verified; no claim is changed")
		}
	}
	// A claim carrying the release mark was decided already (its record
	// was written first): only its delete and finalizer removal remain.
	for _, ref := range s.released {
		if err := x.Claims.ReleaseOrphaned(ctx, ref); err != nil {
			return x.releaseError(ctx, p, digest, err)
		}
	}
	if len(s.held) > 0 {
		readAt := x.now()
		a, why := x.prove(ctx, t, s, readAt)
		if why != "" {
			if !x.now().Before(fr.Spec.NotAfter.Time) {
				return x.finish(ctx, p, digest, false, ReasonClaimProofMissing,
					"no proof by the request's notAfter ("+why+"); the claims stay Orphaned")
			}
			return x.pending(p, ReasonClaimProofMissing, "nothing is released: "+why)
		}
		if !recorded && !mutationOff(guardClaimReleaseAuditRecord) {
			cr := &ClaimReleaseRecord{VMUID: t.ownerUID, BindingID: bytes.Clone(t.bindingID), Claims: slices.Clone(t.names),
				Proof: ClaimProofPlacementDeleted, AnswerDigest: bytes.Clone(a.AnswerDigest)}
			if _, err := ha.Authority.AppendHostAction(ctx, t.provider.UID, LogRecord{HostID: t.host,
				EnrolmentID: hex.EncodeToString(a.EnrolmentID),
				HostAction:  &HostActionRecord{Action: HostActionClaimRelease, RequestUID: string(fr.UID), SpecDigest: digest, ClaimRelease: cr}}); err != nil {
				return p.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("write the claim release record: %w", err))
			}
		}
		if why := judgeClaimProof(a, t, readAt, x.now()); why != "" {
			// The record took longer than the proof lasts: asked again.
			return x.pending(p, ReasonClaimProofMissing, "nothing is released: "+why)
		}
		for _, ref := range s.held {
			if err := x.Claims.ReleaseOrphaned(ctx, ref); err != nil {
				return x.releaseError(ctx, p, digest, err)
			}
		}
		used = &ClaimReleaseRecord{VMUID: t.ownerUID, BindingID: bytes.Clone(t.bindingID), Claims: slices.Clone(t.names),
			Proof: ClaimProofPlacementDeleted, AnswerDigest: bytes.Clone(a.AnswerDigest), EnrolmentID: bytes.Clone(a.EnrolmentID)}
		log.Info("Network address claims released by an approved recovery request", "request", client.ObjectKeyFromObject(fr),
			"requestUID", fr.UID, "claims", t.names, "host", t.host, "proof", ClaimProofPlacementDeleted,
			"answerSHA256", hex.EncodeToString(a.AnswerDigest), "enrolment", hex.EncodeToString(a.EnrolmentID))
	}
	p.used = used
	return x.finish(ctx, p, digest, true, ReasonCompleted, fmt.Sprintf("released %d claims on the host's signed proof that the "+
		"placement is deleted (%d were already released)", len(s.held)+len(s.released), s.gone))
}

// releaseError is the evaluation after a claim's release failed: a claim
// that changed since it was read is read again at the next pass; one that
// is not releasable ends the request.
func (x *ClaimReleaseExecutor) releaseError(ctx context.Context, p *claimReleasePass, digest string, err error) RecoveryEvaluation {
	if errors.Is(err, netclaim.ErrNotHeld) {
		return x.finish(ctx, p, digest, false, ReasonClaimNotReleasable, err.Error()+"; the claims not yet released stay Orphaned")
	}
	return p.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("release a claim: %w", err))
}

// pending keeps the request Executing with the host pending and reason.
func (x *ClaimReleaseExecutor) pending(p *claimReleasePass, reason, msg string) RecoveryEvaluation {
	p.setHost(infrav1alpha1.HostStepPending, msg)
	return p.out(infrav1alpha1.PhaseExecuting, metav1.ConditionFalse, reason, msg, claimReleaseRequeue)
}

// finish records the request's end in the authority log, then reports it.
func (x *ClaimReleaseExecutor) finish(ctx context.Context, p *claimReleasePass, digest string, completed bool, reason,
	msg string) RecoveryEvaluation {
	var cr *ClaimReleaseRecord
	if completed {
		cr = p.used
	}
	if _, err := x.HostActions.Authority.FinishClaimRelease(ctx, p.fr.Spec.ProviderUID, string(p.fr.UID), digest,
		completed, cr); err != nil {
		return p.transient(infrav1alpha1.PhaseExecuting, fmt.Errorf("record the request's end in the authority log: %w", err))
	}
	if completed {
		p.setHost(infrav1alpha1.HostStepApplied, msg)
		return p.out(infrav1alpha1.PhaseCompleted, metav1.ConditionTrue, reason, msg, 0)
	}
	p.setHost(infrav1alpha1.HostStepFailed, msg)
	return p.out(infrav1alpha1.PhaseFailed, metav1.ConditionFalse, reason, msg, 0)
}

// setHost reports the request's one host.
func (p *claimReleasePass) setHost(step infrav1alpha1.RecoveryHostStep, reason string) {
	if p.t.host == "" {
		return
	}
	p.st.Hosts = []infrav1alpha1.RecoveryHostStatus{{ProviderUID: p.fr.Spec.ProviderUID, Namespace: p.fr.Namespace, Name: p.t.host,
		Step: step, Reason: truncateReason(reason)}}
	p.st.HostsOmitted = 0
}
