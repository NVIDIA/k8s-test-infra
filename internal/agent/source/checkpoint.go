// Copyright 2026 NVIDIA CORPORATION
// SPDX-License-Identifier: Apache-2.0

package source

import (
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

// Only a missing record in an opened checkpoint directory is absence; ENOENT
// opening the directory itself does not establish that there was no owner.
var errCheckpointAbsent = fmt.Errorf("open delivery checkpoint: %w", os.ErrNotExist)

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
	Owner     *delivery.NodeIdentity `json:"owner,omitempty"`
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
	if doc.Owner != nil {
		if err := (delivery.Request{Node: *doc.Owner}).Validate(); err != nil {
			return checkpointContents{}, fmt.Errorf("invalid checkpoint owner: %w", err)
		}
	}
	contents := checkpointContents{ownershipKnown: true, owned: doc.Owner != nil}
	if doc.Authority != authority {
		return contents, errors.New("checkpoint control-plane authority does not match")
	}
	if doc.Owner != nil && *doc.Owner != node {
		return contents, errors.New("checkpoint owner does not match the verified Node")
	}
	request := delivery.Request{Node: node}
	var snapshot, intent *delivery.Response
	if len(doc.Snapshot) != 0 {
		decoded, err := delivery.DecodeResponse(doc.Snapshot, request)
		if err != nil {
			return contents, err
		}
		if decoded.State == delivery.Assigned && !contents.owned {
			return contents, errors.New("assigned checkpoint has no delivery owner")
		}
		snapshot = &decoded
	}
	if len(doc.Intent) != 0 {
		decoded, err := delivery.DecodeResponse(doc.Intent, request)
		if err != nil {
			return contents, fmt.Errorf("decode delivery mutation intent: %w", err)
		}
		if snapshot != nil {
			if err := decoded.ValidateSuccessor(*snapshot); err != nil {
				return contents, fmt.Errorf("validate delivery mutation intent: %w", err)
			}
		}
		intent = &decoded
	}
	contents.snapshot, contents.intent = snapshot, intent
	return contents, nil
}

func readCheckpoint(dir *os.File) (_ []byte, err error) {
	fd, err := unix.Openat(int(dir.Fd()), checkpointName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, errCheckpointAbsent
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
	if err := unix.Unlinkat(int(dir.Fd()), checkpointName, 0); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("clear delivery checkpoint: %w", err)
	}
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync checkpoint directory: %w", err)
	}
	return nil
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
