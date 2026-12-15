// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package source

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/sys/unix"

	"github.com/NVIDIA/k8s-test-infra/internal/sgpu/delivery"
)

const (
	checkpointName    = "last-applied.json"
	checkpointVersion = 1
	checkpointLimit   = 8 << 20
)

// Only a missing record in an unreserved, opened directory is absence.
// A missing receipt after reservation means ownership is unknown.
var errCheckpointAbsent = fmt.Errorf("open delivery checkpoint: %w", os.ErrNotExist)

// With no applied cursor or intent, a no-owner receipt is independent of
// Node and authority. The same receipt is used for bootstrap and stale clear.
const noOwnerCheckpoint = `{"version":1,"owner":null}`

// The caller owns a private, persistent directory and serializes commits.
// A checkpoint stores ownership, the last completed input, and any newer
// input authorized to mutate the host, not the staged host files.
type deliveryCheckpoint struct {
	dir       string
	authority string
}

type checkpointDocument struct {
	Version   int                    `json:"version"`
	Authority string                 `json:"authority"`
	Owner     *delivery.NodeIdentity `json:"owner"`
	Snapshot  json.RawMessage        `json:"snapshot,omitempty"`
	Intent    json.RawMessage        `json:"intent,omitempty"`
}

type checkpointContents struct {
	ownershipKnown bool
	owned          bool
	snapshot       *delivery.Response // last completed reconcile for the verified Node and authority
	intent         *delivery.Response // durable floor for fresh offers (not an applied receipt)
}

func (s deliveryCheckpoint) openDir() (*os.File, error) {
	fd, err := unix.Open(s.dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open checkpoint directory: %w", err)
	}
	dir := os.NewFile(uintptr(fd), s.dir)
	info, err := dir.Stat()
	if err == nil && info.Mode().Perm() != 0o700 {
		err = errors.New("checkpoint directory permissions must be 0700")
	}
	if err != nil {
		return nil, errors.Join(err, dir.Close())
	}
	return dir, nil
}

func (s deliveryCheckpoint) load(node delivery.NodeIdentity) (_ checkpointContents, err error) {
	dir, err := s.openDir()
	if err != nil {
		return checkpointContents{}, err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()

	data, err := readCheckpoint(dir)
	if err != nil {
		return checkpointContents{}, err
	}
	if bytes.Equal(data, []byte(noOwnerCheckpoint)) {
		return checkpointContents{ownershipKnown: true}, nil
	}
	var doc checkpointDocument
	if err := json.Unmarshal(data, &doc); err != nil {
		return checkpointContents{}, fmt.Errorf("decode delivery checkpoint: %w", err)
	}
	return doc.forNode(node, s.authority)
}

func (doc checkpointDocument) forNode(node delivery.NodeIdentity, authority string) (checkpointContents, error) {
	if doc.Version != checkpointVersion || doc.Authority == "" {
		return checkpointContents{}, errors.New("unsupported checkpoint version or missing control-plane authority")
	}
	var contents checkpointContents
	if doc.Owner != nil {
		if err := (delivery.Request{Node: *doc.Owner}).Validate(); err != nil {
			return contents, fmt.Errorf("invalid checkpoint owner: %w", err)
		}
		// A trustworthy owner still authorizes cold cleanup when its cached
		// responses are unusable. Ownerless records must be consistent first.
		contents.ownershipKnown, contents.owned = true, true
	}
	snapshot, intent, err := doc.decodeResponses()
	if err != nil {
		return contents, err
	}
	if !contents.owned && snapshot == nil && intent == nil {
		return contents, errors.New("empty checkpoint lacks an explicit no-owner receipt")
	}
	contents.ownershipKnown = true
	if err := doc.validateBinding(node, authority, snapshot, intent); err != nil {
		return contents, err
	}
	contents.snapshot, contents.intent = snapshot, intent
	return contents, nil
}

func (doc checkpointDocument) decodeResponses() (snapshot, intent *delivery.Response, err error) {
	if len(doc.Snapshot) != 0 {
		decoded, err := decodeCheckpointResponse(doc.Snapshot, doc.Owner)
		if err != nil {
			return nil, nil, err
		}
		if decoded.State == delivery.Assigned && doc.Owner == nil {
			return nil, nil, errors.New("assigned checkpoint has no delivery owner")
		}
		snapshot = &decoded
	}
	intent, err = doc.decodeIntent(snapshot)
	return snapshot, intent, err
}

func (doc checkpointDocument) decodeIntent(snapshot *delivery.Response) (*delivery.Response, error) {
	if len(doc.Intent) == 0 {
		return nil, nil
	}
	decoded, err := decodeCheckpointResponse(doc.Intent, doc.Owner)
	if err != nil {
		return nil, fmt.Errorf("decode delivery mutation intent: %w", err)
	}
	// Cold cleanup can keep an assignment intent as a floor without
	// ownership. An incomplete withdrawal cannot release ownership.
	if decoded.State == delivery.Unassigned && doc.Owner == nil {
		return nil, errors.New("withdrawal intent has no delivery owner")
	}
	if snapshot != nil {
		if err := decoded.ValidateSuccessor(*snapshot); err != nil {
			return nil, fmt.Errorf("validate delivery mutation intent: %w", err)
		}
	}
	return &decoded, nil
}

func (doc checkpointDocument) validateBinding(node delivery.NodeIdentity, authority string, snapshot, intent *delivery.Response) error {
	if doc.Authority != authority {
		return errors.New("checkpoint control-plane authority does not match")
	}
	if doc.Owner != nil && *doc.Owner != node {
		return errors.New("checkpoint owner does not match the verified Node")
	}
	if (snapshot != nil && snapshot.Node != node) || (intent != nil && intent.Node != node) {
		return errors.New("checkpoint response does not match the verified Node")
	}
	return nil
}

func decodeCheckpointResponse(data json.RawMessage, owner *delivery.NodeIdentity) (delivery.Response, error) {
	if owner != nil {
		return delivery.DecodeResponse(data, delivery.Request{Node: *owner})
	}
	// Validate the record against its own identity before deciding whether
	// a consistent but stale ownerless receipt can be ignored.
	var envelope struct {
		Node delivery.NodeIdentity `json:"node"`
	}
	if err := json.Unmarshal(data, &envelope); err != nil {
		return delivery.Response{}, err
	}
	return delivery.DecodeResponse(data, delivery.Request{Node: envelope.Node})
}

func readCheckpoint(dir *os.File) (_ []byte, err error) {
	dfd := int(dir.Fd())
	fd, err := unix.Openat(dfd, checkpointName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return nil, missingCheckpointError(dfd)
	}
	if err != nil {
		return nil, fmt.Errorf("open delivery checkpoint: %w", err)
	}
	f := os.NewFile(uintptr(fd), checkpointName)
	defer func() { err = errors.Join(err, f.Close()) }()
	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat delivery checkpoint: %w", err)
	}
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return nil, errors.New("checkpoint must be a regular 0600 file")
	}
	data, err := io.ReadAll(io.LimitReader(f, checkpointLimit+1))
	if err != nil {
		return nil, fmt.Errorf("read delivery checkpoint: %w", err)
	}
	if len(data) > checkpointLimit {
		return nil, errors.New("delivery checkpoint exceeds size limit")
	}
	return data, nil
}

func missingCheckpointError(dfd int) error {
	var marker unix.Stat_t
	switch err := unix.Fstatat(dfd, hostAssetReservation, &marker, unix.AT_SYMLINK_NOFOLLOW); {
	case err == nil:
		return errors.New("reserved delivery checkpoint is missing; resolve host state offline before starting delivery")
	case errors.Is(err, unix.ENOENT):
		return errCheckpointAbsent
	default:
		return fmt.Errorf("inspect host asset reservation: %w", err)
	}
}

// save promotes a reconciled snapshot and releases ownership on a tombstone.
// A directory sync failure must not advance the caller's cursor even if a new
// record is already visible to a process that subsequently starts.
func (s deliveryCheckpoint) save(snapshot delivery.Response) error {
	var owner *delivery.NodeIdentity
	if snapshot.State == delivery.Assigned {
		owner = &snapshot.Node
	}
	return s.record(owner, &snapshot, nil)
}

// record atomically updates the write-ahead intent and ownership without
// acknowledging the intent. The caller passes the existing applied receipt.
func (s deliveryCheckpoint) record(owner *delivery.NodeIdentity, snapshot, intent *delivery.Response) (err error) {
	doc := checkpointDocument{Version: checkpointVersion, Authority: s.authority, Owner: owner}
	if snapshot != nil {
		doc.Snapshot, err = json.Marshal(snapshot)
		if err != nil {
			return fmt.Errorf("encode delivery snapshot: %w", err)
		}
	}
	if intent != nil {
		doc.Intent, err = json.Marshal(intent)
		if err != nil {
			return fmt.Errorf("encode delivery mutation intent: %w", err)
		}
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("encode delivery checkpoint: %w", err)
	}
	if len(data) > checkpointLimit {
		return errors.New("delivery checkpoint exceeds size limit")
	}
	dir, err := s.openDir()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	return promoteCheckpoint(dir, data)
}

func (s deliveryCheckpoint) clear() (err error) {
	dir, err := s.openDir()
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, dir.Close()) }()
	return promoteCheckpoint(dir, []byte(noOwnerCheckpoint))
}

func promoteCheckpoint(dir *os.File, data []byte) (err error) {
	dfd := int(dir.Fd())
	tmp := ".checkpoint-" + rand.Text()
	fd, err := unix.Openat(dfd, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return fmt.Errorf("create temporary checkpoint: %w", err)
	}
	defer func() {
		if removeErr := unix.Unlinkat(dfd, tmp, 0); removeErr != nil && !errors.Is(removeErr, unix.ENOENT) {
			err = errors.Join(err, fmt.Errorf("remove temporary checkpoint: %w", removeErr))
		}
	}()
	f := os.NewFile(uintptr(fd), tmp)
	_, writeErr := f.Write(data)
	if writeErr == nil {
		writeErr = f.Sync()
	}
	if err := errors.Join(writeErr, f.Close()); err != nil {
		return fmt.Errorf("write temporary checkpoint: %w", err)
	}
	if err := unix.Renameat(dfd, tmp, dfd, checkpointName); err != nil {
		return fmt.Errorf("promote delivery checkpoint: %w", err)
	}
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync checkpoint directory: %w", err)
	}
	return nil
}
