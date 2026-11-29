package acprunner

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Credential lifecycle states. A version moves forward only:
//
//	staged  --bind-->  bound  --replacement-->  retired  --drain-->  (removed)
//	   |                 |                        |
//	   +--stage TTL----- +--revoke---------------+--> revoked (secret erased)
//
// "staged" exists between Stage and Bind: the gateway writes the secret to the
// runner first, commits the graph revision, then binds the version. A staged
// version cannot serve turns. Probe-verified stages survive until bind or until
// the gateway reconciles them against the durable graph.
type credentialState string

const (
	credentialStaged  credentialState = "staged"
	credentialBound   credentialState = "bound"
	credentialRetired credentialState = "retired"
	credentialRevoked credentialState = "revoked"
)

const (
	maxSecretBytes     = 8 << 10
	credentialDirPerm  = 0o700
	credentialFilePerm = 0o600
	// defaultStagedTTL bounds how long a staged-but-unbound secret may exist.
	defaultStagedTTL = 15 * time.Minute
	// defaultMaxLeaseTTL caps a single turn lease.
	defaultMaxLeaseTTL = 6 * time.Hour
	maxLeaseIDBytes    = 32
	storeIdentityFile  = "store-identity.key"
)

// Credential errors are typed so the RPC layer can map them to stable codes
// without inspecting strings.
var (
	ErrCredentialNotFound   = errors.New("acprunner: credential not found")
	ErrCredentialNotStaged  = errors.New("acprunner: credential version is not staged")
	ErrCredentialNotBound   = errors.New("acprunner: credential version is not bound")
	ErrCredentialRevoked    = errors.New("acprunner: credential version is revoked")
	ErrCredentialProfile    = errors.New("acprunner: credential version belongs to another profile")
	ErrGraphRevision        = errors.New("acprunner: graph revision does not match the staged version")
	ErrSecretEmpty          = errors.New("acprunner: credential secret is empty")
	ErrSecretTooLarge       = errors.New("acprunner: credential secret exceeds the size limit")
	ErrUnsupportedAuth      = errors.New("acprunner: profile does not support the requested authentication method")
	ErrLeaseNotFound        = errors.New("acprunner: lease not found")
	ErrLeaseExpired         = errors.New("acprunner: lease expired")
	ErrLeaseGeneration      = errors.New("acprunner: lease belongs to another runner generation")
	ErrLeaseTTL             = errors.New("acprunner: invalid lease lifetime")
	ErrCredentialStore      = errors.New("acprunner: credential store is closed")
	ErrCredentialStoreHeld  = errors.New("acprunner: another runner holds the credential store")
	ErrCredentialStoreOwner = errors.New("acprunner: credential directory is owned by another user")
)

// CredentialInfo is the redacted view of one credential version. It never
// carries the secret or any prefix of it: the fingerprint is a SHA-256 prefix
// used to correlate a stage with an evidence record, nothing more.
type CredentialInfo struct {
	StageID          string          `json:"stageId"`
	InstanceID       string          `json:"instanceId"`
	ProfileID        string          `json:"profileId"`
	Version          uint64          `json:"version"`
	State            credentialState `json:"state"`
	GraphRevision    uint64          `json:"graphRevision"`
	AuthMethod       string          `json:"authMethod"`
	Fingerprint      string          `json:"fingerprint"`
	RunnerGeneration uint64          `json:"runnerGeneration"`
	StagedAt         time.Time       `json:"stagedAt"`
	BoundAt          *time.Time      `json:"boundAt,omitempty"`
	RevokedAt        *time.Time      `json:"revokedAt,omitempty"`
	Leases           int             `json:"leases"`
}

// StageRequest writes one write-only secret version for an instance. The
// gateway then commits the graph revision it passed here and calls Bind with
// the same revision.
type StageRequest struct {
	InstanceID    string `json:"instanceId"`
	ProfileID     string `json:"profileId"`
	AuthMethod    string `json:"authMethod"`
	Secret        string `json:"secret"`
	GraphRevision uint64 `json:"graphRevision"`
	StageID       string `json:"stageId,omitempty"`
}

// BindRequest activates a previously staged version.
type BindRequest struct {
	StageID       string `json:"stageId"`
	InstanceID    string `json:"instanceId"`
	Version       uint64 `json:"version"`
	GraphRevision uint64 `json:"graphRevision"`
}

// RevokeRequest revokes one version, or every version of an instance when
// Version is zero. Matching live leases are returned so the caller can cancel
// exactly the turns that hold them.
type RevokeRequest struct {
	InstanceID         string `json:"instanceId"`
	Version            uint64 `json:"version"`
	StageID            string `json:"stageId,omitempty"`
	GraphRevision      uint64 `json:"graphRevision,omitempty"`
	MatchGraphRevision bool   `json:"matchGraphRevision,omitempty"`
}

// RevokeResult reports what revocation affected.
type RevokeResult struct {
	Info             []CredentialInfo `json:"info"`
	CancelledLeases  []Lease          `json:"cancelledLeases"`
	AlreadyRevoked   bool             `json:"alreadyRevoked"`
	InstanceProvided bool             `json:"instanceKnown"`
}

// LeaseRequest acquires a generation-scoped credential lease for one turn.
// Owner is the opaque turn ID; it is the only handle revocation needs.
type LeaseRequest struct {
	InstanceID string
	Version    uint64
	ProfileID  string
	Owner      string
	TTL        time.Duration
}

// Lease is one live generation-scoped credential lease. A turn holds its lease
// until workspace and process cleanup completes.
type Lease struct {
	ID         string    `json:"id"`
	InstanceID string    `json:"instanceId"`
	Version    uint64    `json:"version"`
	ProfileID  string    `json:"profileId"`
	Owner      string    `json:"owner"`
	Generation uint64    `json:"generation"`
	AcquiredAt time.Time `json:"acquiredAt"`
	ExpiresAt  time.Time `json:"expiresAt"`
}

// CredentialReference is one durable reference the gateway holds in its config
// graph: instance, version and the graph revision that references it.
type CredentialReference struct {
	InstanceID    string `json:"instanceId"`
	Version       uint64 `json:"version"`
	GraphRevision uint64 `json:"graphRevision"`
	ProfileID     string `json:"profileId"`
}

// ReconcileRequest is sent by the gateway after either side restarts.
// References is the complete set of credentials the committed graph uses.
type ReconcileRequest struct {
	References     []CredentialReference `json:"references"`
	ReferencesOnly bool                  `json:"referencesOnly,omitempty"`
}

// ReconcileResult reports what crash reconciliation removed, retained and
// found missing or mismatched. ExpiredLeases names turns whose lease outlived
// its TTL and must be cancelled by the caller; the identities stay recorded
// on the version until the caller's cleanup releases them, so a failed
// cancellation can be retried and the version's reap stays delayed until the
// process cleanup is confirmed.
type ReconcileResult struct {
	Removed        []CredentialInfo      `json:"removed"`
	Retained       []CredentialInfo      `json:"retained"`
	Missing        []CredentialReference `json:"missing"`
	Mismatched     []CredentialReference `json:"mismatched"`
	ExpiredLeases  []Lease               `json:"expiredLeases"`
	RemovedSecrets int                   `json:"removedSecrets"`
}

// CredentialStatus is the per-instance status view.
type CredentialStatus struct {
	InstanceID   string           `json:"instanceId"`
	BoundVersion uint64           `json:"boundVersion"`
	Versions     []CredentialInfo `json:"versions"`
}

// CredentialStore is the runner's write-only credential volume. All mutations
// are persisted atomically before they are acknowledged. Secrets never leave
// the store except through Secret, which requires a live lease.
type CredentialStore struct {
	dir         string
	identityKey ed25519.PrivateKey
	generation  uint64
	stagedTTL   time.Duration
	maxLease    time.Duration
	now         func() time.Time
	log         *slog.Logger
	releaseLock func()

	mu        sync.Mutex
	instances map[string]*instanceCredentials
	closed    bool
}

type instanceCredentials struct {
	instanceID   string
	lastBound    uint64
	nextVersion  uint64
	boundVersion uint64
	versions     map[uint64]*credentialVersion
}

type credentialVersion struct {
	recovered      bool
	graphConfirmed bool
	credentialMeta
	leases map[string]*Lease
}

// credentialMeta is the persisted, secret-free part of a version.
type credentialMeta struct {
	StageID          string          `json:"stageId"`
	ProbeVerified    bool            `json:"probeVerified,omitempty"`
	BridgeStageID    bool            `json:"bridgeStageId,omitempty"`
	Version          uint64          `json:"version"`
	ProfileID        string          `json:"profileId"`
	State            credentialState `json:"state"`
	GraphRevision    uint64          `json:"graphRevision"`
	AuthMethod       string          `json:"authMethod"`
	Fingerprint      string          `json:"fingerprint"`
	RunnerGeneration uint64          `json:"runnerGeneration"`
	StagedAt         time.Time       `json:"stagedAt"`
	BoundAt          *time.Time      `json:"boundAt,omitempty"`
	RevokedAt        *time.Time      `json:"revokedAt,omitempty"`
}

// instanceManifest is the persisted per-instance index.
type instanceManifest struct {
	InstanceID   string           `json:"instanceId"`
	LastBound    uint64           `json:"lastBound"`
	NextVersion  uint64           `json:"nextVersion"`
	BoundVersion uint64           `json:"boundVersion"`
	Versions     []credentialMeta `json:"versions"`
}

// CredentialStoreOption customizes a store (tests inject the clock).
type CredentialStoreOption func(*CredentialStore)

// WithClock overrides the store clock. It exists for tests only.
func WithClock(now func() time.Time) CredentialStoreOption {
	return func(s *CredentialStore) {
		if now != nil {
			s.now = now
		}
	}
}

// WithLogger sets the store logger.
func WithLogger(log *slog.Logger) CredentialStoreOption {
	return func(s *CredentialStore) {
		if log != nil {
			s.log = log
		}
	}
}

// OpenCredentialStore opens (creating when needed) the credential volume.
// Loading preserves stages for graph reconciliation. Retired versions have
// no live leases after a restart, and bound
// versions whose secret file is gone are downgraded to revoked rather than
// silently serving.
func OpenCredentialStore(dir string, generation uint64, opts ...CredentialStoreOption) (*CredentialStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("%w: credential directory is empty", ErrCredentialStore)
	}
	if generation == 0 {
		return nil, fmt.Errorf("%w: runner generation must be non-zero", ErrCredentialStore)
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: resolve credential directory: %v", ErrCredentialStore, err)
	}
	if err := os.MkdirAll(abs, credentialDirPerm); err != nil {
		return nil, fmt.Errorf("%w: create credential directory: %v", ErrCredentialStore, err)
	}
	// Verify the owner before touching an existing volume. Hold the platform
	// lock before loading or mutating its contents, even within this process.
	if err := verifyCredentialVolumeOwner(abs); err != nil {
		return nil, err
	}
	releaseLock, err := lockCredentialVolumeFile(abs)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(abs, credentialDirPerm); err != nil {
		releaseLock()
		return nil, fmt.Errorf("%w: restrict credential directory: %v", ErrCredentialStore, err)
	}
	identityKey, err := loadCredentialStoreKey(abs)
	if err != nil {
		releaseLock()
		return nil, fmt.Errorf("%w: load credential store identity: %v", ErrCredentialStore, err)
	}
	s := &CredentialStore{
		dir:         abs,
		identityKey: identityKey,
		generation:  generation,
		stagedTTL:   defaultStagedTTL,
		maxLease:    defaultMaxLeaseTTL,
		now:         func() time.Time { return time.Now().UTC() },
		log:         slog.Default(),
		releaseLock: releaseLock,
		instances:   map[string]*instanceCredentials{},
	}
	for _, opt := range opts {
		opt(s)
	}
	if err := s.load(); err != nil {
		releaseLock()
		return nil, err
	}
	return s, nil
}

// loadCredentialStoreKey initializes the volume's signing key exactly once.
// Publish a synced file without replacing an identity another opener created.
func loadCredentialStoreKey(dir string) (ed25519.PrivateKey, error) {
	path := filepath.Join(dir, storeIdentityFile)
	seed, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		if err := createCredentialStoreKey(path); err != nil {
			return nil, err
		}
		seed, err = os.ReadFile(path)
	}
	if err != nil {
		return nil, err
	}
	if len(seed) != ed25519.SeedSize {
		return nil, errors.New("invalid credential store identity key")
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func createCredentialStoreKey(path string) error {
	seed := make([]byte, ed25519.SeedSize)
	if _, err := rand.Read(seed); err != nil {
		return err
	}
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".store-identity-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, writeErr := tmp.Write(seed)
	if err := errors.Join(writeErr, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	syncDir(dir)
	return nil
}

func validCredentialID(id string) bool {
	raw, err := hex.DecodeString(id)
	return err == nil && len(raw) == 16
}

// ID identifies the credential volume across runner process restarts.
func (s *CredentialStore) ID() string {
	return base64.RawURLEncoding.EncodeToString(s.identityKey.Public().(ed25519.PublicKey))
}

// Generation returns the runner generation this store is bound to.
func (s *CredentialStore) Generation() uint64 { return s.generation }

// Dir returns the credential volume root (used for container setup checks).
func (s *CredentialStore) Dir() string { return s.dir }

func (s *CredentialStore) load() error {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return fmt.Errorf("%w: read credential directory: %v", ErrCredentialStore, err)
	}
	// Startup hygiene: a crash between an atomic write and its rename can
	// leave secret-bearing temporary files. The volume lock guarantees no
	// other process is mid-write, so abandoned temporaries are removed now;
	// one that cannot be removed fails startup closed instead of leaving
	// secret material behind for a later process to inherit.
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".store-identity-") {
			// A crashed atomic identity write leaves a file; anything else
			// under this prefix inside the exclusive volume is equally
			// garbage.
			if err := os.Remove(filepath.Join(s.dir, entry.Name())); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: remove abandoned store identity temporary %q: %v", ErrCredentialStore, entry.Name(), err)
			}
		}
	}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "i-") {
			continue
		}
		dir := filepath.Join(s.dir, entry.Name())
		raw, err := os.ReadFile(filepath.Join(dir, "state.json"))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				// Orphaned directory (crash between mkdir and manifest write):
				// remove any secret files so nothing unaccounted for survives.
				if oerr := s.removeOrphanSecrets(dir); oerr != nil {
					return oerr
				}
				continue
			}
			return fmt.Errorf("%w: read credential manifest: %v", ErrCredentialStore, err)
		}
		var manifest instanceManifest
		if err := json.Unmarshal(raw, &manifest); err != nil {
			return fmt.Errorf("%w: decode credential manifest: %v", ErrCredentialStore, err)
		}
		inst := &instanceCredentials{
			instanceID:   manifest.InstanceID,
			nextVersion:  manifest.NextVersion,
			lastBound:    max(manifest.LastBound, manifest.BoundVersion),
			boundVersion: manifest.BoundVersion,
			versions:     map[uint64]*credentialVersion{},
		}
		if inst.instanceID == "" {
			continue
		}
		dirty := false
		for _, meta := range manifest.Versions {
			if meta.StageID == "" {
				id, err := randomID()
				if err != nil {
					return err
				}
				meta.StageID = id
				dirty = true
			}
			switch meta.State {
			case credentialStaged:
				if _, err := os.Stat(s.secretPath(dir, meta.Version)); err != nil {
					if !errors.Is(err, os.ErrNotExist) {
						return err
					}
					dirty = true
					continue
				}
				inst.versions[meta.Version] = &credentialVersion{credentialMeta: meta, leases: map[string]*Lease{}, recovered: true}
			case credentialRetired:
				// Leases are in-memory; after a restart none can be live.
				s.removeSecret(dir, meta.Version)
				dirty = true
				continue
			case credentialRevoked:
				s.removeSecret(dir, meta.Version)
				inst.versions[meta.Version] = &credentialVersion{credentialMeta: meta, leases: map[string]*Lease{}}
			case credentialBound:
				if _, err := os.Stat(s.secretPath(dir, meta.Version)); err != nil {
					// The durable reference outlived its secret: surface it as
					// revoked instead of failing the whole volume.
					meta.State = credentialRevoked
					meta.RevokedAt = ptrTime(s.now())
					dirty = true
					if inst.boundVersion == meta.Version {
						inst.boundVersion = 0
					}
					s.log.Warn("acprunner credential secret missing on load; marking version revoked",
						"instance", manifest.InstanceID, "version", meta.Version)
				}
				inst.versions[meta.Version] = &credentialVersion{credentialMeta: meta, leases: map[string]*Lease{}}
			default:
				dirty = true
			}
		}
		for _, v := range manifest.Versions {
			if v.Version >= inst.nextVersion {
				if v.Version == ^uint64(0) {
					return ErrCredentialStore
				}
				inst.nextVersion = v.Version + 1
				dirty = true
			}
		}
		if inst.nextVersion == 0 {
			inst.nextVersion = 1
			dirty = true
		}
		files, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		live := make(map[string]bool, len(inst.versions))
		for v, entry := range inst.versions {
			if entry.State != credentialRevoked {
				live[filepath.Base(s.secretPath(dir, v))] = true
			}
		}
		for _, file := range files {
			if strings.HasSuffix(file.Name(), ".tmp") {
				if err := os.Remove(filepath.Join(dir, file.Name())); err != nil {
					return fmt.Errorf("%w: remove abandoned manifest temporary %q of %q: %v", ErrCredentialStore, file.Name(), manifest.InstanceID, err)
				}
				continue
			}
			if strings.HasSuffix(file.Name(), ".secret") && !live[file.Name()] {
				if err := os.Remove(filepath.Join(dir, file.Name())); err != nil {
					return fmt.Errorf("%w: remove unaccounted secret %q of %q: %v", ErrCredentialStore, file.Name(), manifest.InstanceID, err)
				}
			}
		}
		s.instances[inst.instanceID] = inst
		if dirty {
			if err := s.saveInstance(inst); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *CredentialStore) removeOrphanSecrets(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("%w: read orphaned credential directory: %v", ErrCredentialStore, err)
	}
	for _, entry := range entries {
		// Temporary and secret names are inspected regardless of shape: a
		// directory named like an abandoned temporary or a secret must not
		// survive the sweep, and a cleanup failure fails startup closed - an
		// empty directory is removed, one that cannot be removed stops the
		// open instead of leaving uninspected material for the next process.
		name := entry.Name()
		if strings.HasSuffix(name, ".secret") || strings.HasSuffix(name, ".tmp") {
			if err := os.Remove(filepath.Join(dir, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("%w: remove orphaned credential %q: %v", ErrCredentialStore, name, err)
			}
		}
	}
	return nil
}

// Stage writes one write-only secret version. The secret is fingerprinted for
// correlation and never returned.
func (s *CredentialStore) Stage(req StageRequest) (CredentialInfo, error) {
	if strings.TrimSpace(req.InstanceID) == "" {
		return CredentialInfo{}, fmt.Errorf("%w: instance id is empty", ErrCredentialStore)
	}
	if strings.TrimSpace(req.ProfileID) == "" {
		return CredentialInfo{}, fmt.Errorf("%w: profile id is empty", ErrCredentialStore)
	}
	if req.Secret == "" {
		return CredentialInfo{}, ErrSecretEmpty
	}
	if len(req.Secret) > maxSecretBytes {
		return CredentialInfo{}, ErrSecretTooLarge
	}
	if strings.ContainsAny(req.Secret, "\x00\n\r") {
		return CredentialInfo{}, fmt.Errorf("%w: secret contains control characters", ErrSecretEmpty)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return CredentialInfo{}, ErrCredentialStore
	}
	inst := s.instances[req.InstanceID]
	if inst == nil {
		inst = &instanceCredentials{instanceID: req.InstanceID, nextVersion: 1, versions: map[uint64]*credentialVersion{}}
	}
	version := inst.nextVersion
	if version == 0 || version == ^uint64(0) {
		return CredentialInfo{}, fmt.Errorf("%w: credential version exhausted", ErrCredentialStore)
	}
	now := s.now()
	stageID := req.StageID
	if stageID == "" {
		var err error
		stageID, err = randomID()
		if err != nil {
			return CredentialInfo{}, err
		}
	} else {
		if !validCredentialID(stageID) || req.GraphRevision == 0 {
			return CredentialInfo{}, ErrCredentialNotStaged
		}
		for _, ver := range inst.versions {
			if stageID == ver.StageID {
				return CredentialInfo{}, ErrCredentialNotStaged
			}
		}
	}
	meta := credentialMeta{
		StageID:          stageID,
		BridgeStageID:    req.StageID != "",
		Version:          version,
		ProfileID:        req.ProfileID,
		State:            credentialStaged,
		GraphRevision:    req.GraphRevision,
		AuthMethod:       req.AuthMethod,
		Fingerprint:      secretFingerprint(req.Secret),
		RunnerGeneration: s.generation,
		StagedAt:         now,
	}
	dir := s.instanceDir(req.InstanceID)
	if err := os.MkdirAll(dir, credentialDirPerm); err != nil {
		return CredentialInfo{}, fmt.Errorf("%w: create instance credential directory: %v", ErrCredentialStore, err)
	}
	if err := writeSecretFile(s.secretPath(dir, version), []byte(req.Secret)); err != nil {
		return CredentialInfo{}, err
	}
	inst.nextVersion = version + 1
	inst.versions[version] = &credentialVersion{credentialMeta: meta, leases: map[string]*Lease{}}
	if err := s.saveInstance(inst); err != nil {
		delete(inst.versions, version)
		inst.nextVersion = version
		s.removeSecret(dir, version)
		return CredentialInfo{}, err
	}
	s.instances[req.InstanceID] = inst
	return infoOf(inst, inst.versions[version]), nil
}

// Bind activates a staged version. Binding a new version retires the previous
// bound version: it keeps serving turns that already hold leases, refuses new
// ones, and is removed once its leases drain.
func (s *CredentialStore) Bind(req BindRequest) (CredentialInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return CredentialInfo{}, ErrCredentialStore
	}
	inst := s.instances[req.InstanceID]
	if inst == nil {
		return CredentialInfo{}, ErrCredentialNotFound
	}
	ver := inst.versions[req.Version]
	if ver == nil {
		return CredentialInfo{}, ErrCredentialNotFound
	}
	if req.StageID == "" || req.StageID != ver.StageID {
		return CredentialInfo{}, ErrCredentialNotStaged
	}
	switch ver.State {
	case credentialBound:
		if ver.GraphRevision != req.GraphRevision {
			return CredentialInfo{}, ErrGraphRevision
		}
		return infoOf(inst, ver), nil
	case credentialStaged:
		if ver.Version < inst.lastBound || ver.recovered || (!ver.graphConfirmed && !ver.ProbeVerified && s.now().Sub(ver.StagedAt) >= s.stagedTTL) {
			return CredentialInfo{}, ErrCredentialNotStaged
		}
	case credentialRevoked:
		return CredentialInfo{}, ErrCredentialRevoked
	default:
		return CredentialInfo{}, ErrCredentialNotStaged
	}
	if ver.GraphRevision != req.GraphRevision {
		return CredentialInfo{}, ErrGraphRevision
	}
	previous := cloneInstance(inst)
	now := s.now()
	if old := inst.versions[inst.boundVersion]; old != nil && old.Version != ver.Version {
		old.State = credentialRetired
	}
	ver.State = credentialBound
	ver.BoundAt = ptrTime(now)
	inst.boundVersion = ver.Version
	inst.lastBound = ver.Version
	if err := s.saveInstance(inst); err != nil {
		s.instances[req.InstanceID] = previous
		return CredentialInfo{}, err
	}
	s.collectDrained(inst, nil)
	return infoOf(inst, ver), nil
}

// Revoke erases the secret of one version (or of every version of an instance)
// and returns the leases that must be cancelled. It cancels only matching
// instance/version leases: turns on a rotated replacement keep running.
func (s *CredentialStore) Revoke(req RevokeRequest) (RevokeResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return RevokeResult{}, ErrCredentialStore
	}
	if req.Version == 0 {
		if req.StageID == "" && (req.MatchGraphRevision || req.GraphRevision != 0) {
			return RevokeResult{}, ErrGraphRevision
		}
		if req.StageID != "" && !req.MatchGraphRevision {
			return RevokeResult{}, ErrCredentialNotStaged
		}
	}

	inst := s.instances[req.InstanceID]
	if inst == nil {
		return RevokeResult{}, ErrCredentialNotFound
	}
	res := RevokeResult{InstanceProvided: true}
	targets := make([]*credentialVersion, 0, len(inst.versions))
	if req.Version != 0 {
		ver := inst.versions[req.Version]
		if ver == nil {
			return RevokeResult{}, ErrCredentialNotFound
		}
		targets = append(targets, ver)
	} else if req.StageID != "" {
		// The bridge may have lost the Stage response and only know its
		// preallocated ID. An exact ID and revision can only clean a stage.
		for _, ver := range inst.versions {
			if ver.StageID == req.StageID {
				targets = append(targets, ver)
				break
			}
		}
		if len(targets) == 0 {
			return RevokeResult{}, ErrCredentialNotFound
		}
	} else {
		versions := make([]uint64, 0, len(inst.versions))
		for v := range inst.versions {
			versions = append(versions, v)
		}
		sort.Slice(versions, func(i, j int) bool { return versions[i] < versions[j] })
		for _, v := range versions {
			targets = append(targets, inst.versions[v])
		}
	}
	for _, ver := range targets {
		if (req.MatchGraphRevision || req.GraphRevision != 0) && req.GraphRevision != ver.GraphRevision {
			return RevokeResult{}, ErrGraphRevision
		}
		if req.StageID != "" && (req.StageID != ver.StageID || ver.State != credentialStaged && ver.State != credentialRevoked) {
			return RevokeResult{}, ErrCredentialNotStaged
		}
		if ver.State == credentialStaged && (ver.ProbeVerified || ver.graphConfirmed || ver.recovered || len(ver.leases) > 0) &&
			req.StageID == "" && !req.MatchGraphRevision && req.GraphRevision == 0 {
			return RevokeResult{}, ErrCredentialNotBound
		}
	}
	now := s.now()
	dir := s.instanceDir(req.InstanceID)
	previous := cloneInstance(inst)
	allRevoked := true
	for _, ver := range targets {
		for _, lease := range ver.leases {
			res.CancelledLeases = append(res.CancelledLeases, *lease)
		}
		if ver.State == credentialRevoked {
			res.Info = append(res.Info, infoOf(inst, ver))
			continue
		}
		allRevoked = false
		ver.State = credentialRevoked
		ver.RevokedAt = ptrTime(now)
		if inst.boundVersion == ver.Version {
			inst.boundVersion = 0
		}
		res.Info = append(res.Info, infoOf(inst, ver))
	}
	sort.Slice(res.CancelledLeases, func(i, j int) bool {
		if res.CancelledLeases[i].InstanceID != res.CancelledLeases[j].InstanceID {
			return res.CancelledLeases[i].InstanceID < res.CancelledLeases[j].InstanceID
		}
		return res.CancelledLeases[i].Version < res.CancelledLeases[j].Version
	})
	res.AlreadyRevoked = allRevoked && len(targets) > 0
	if err := s.saveInstance(inst); err != nil {
		s.instances[req.InstanceID] = previous
		return RevokeResult{}, err
	}
	for _, ver := range targets {
		if err := os.Remove(s.secretPath(dir, ver.Version)); err != nil && !errors.Is(err, os.ErrNotExist) {
			// The durable revocation is final. Keep the cancellation identities
			// for a retry while denying access to every revoked version.
			for _, target := range targets {
				target.leases = previous.versions[target.Version].leases
			}
			return res, err
		}
	}
	return res, nil
}

// RetireRequest drains one superseded credential version without
// cancelling its live turns: the predecessor of a same-instance rotation.
// A bound version transitions to retired (its leases keep serving until
// cleanup); a staged version that lost the commit race is revoked (only a
// disposable probe can hold its lease). Retiring is idempotent.
type RetireRequest struct {
	InstanceID         string `json:"instanceId"`
	Version            uint64 `json:"version"`
	StageID            string `json:"stageId,omitempty"`
	GraphRevision      uint64 `json:"graphRevision,omitempty"`
	MatchGraphRevision bool   `json:"matchGraphRevision,omitempty"`
}

// RetireResult reports what a retire affected. CancelledLeases carries the
// probe leases released when a staged predecessor was revoked, so the caller
// can cancel exactly those probes.
type RetireResult struct {
	Info            CredentialInfo `json:"info"`
	AlreadyDraining bool           `json:"alreadyDraining,omitempty"`
	AlreadyRevoked  bool           `json:"alreadyRevoked,omitempty"`
	CancelledLeases []Lease        `json:"cancelledLeases,omitempty"`
}

// Retire is the predecessor cleanup action: it never cancels a live turn's
// lease, it only stops the version from accepting new work. Callers drive
// it from the durable predecessor intent recorded when a rotation's commit
// replaced the reference, so the request must pin the predecessor's own
// graph revision with MatchGraphRevision. Retirement of a bound version -
// including the idempotent retry of its drain - enforces that exact pin: a
// revision without the pin flag never authorizes a drain, and revision zero
// pins a revision-zero version exactly. The stage ID alternative identifies
// only staged cleanup: a staged version, or the revoked tombstone a previous
// staged cleanup left behind; it can never retire a bound or draining
// version.
func (s *CredentialStore) Retire(req RetireRequest) (RetireResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return RetireResult{}, ErrCredentialStore
	}
	if req.InstanceID == "" || req.Version == 0 {
		return RetireResult{}, ErrCredentialNotFound
	}
	inst := s.instances[req.InstanceID]
	if inst == nil {
		return RetireResult{}, ErrCredentialNotFound
	}
	ver := inst.versions[req.Version]
	if ver == nil {
		return RetireResult{}, ErrCredentialNotFound
	}
	// The stage ID alternative only authorizes staged cleanup: a staged
	// version, or the revoked tombstone a previous staged cleanup left behind.
	// It can never identify a bound or draining version - whose retirement is
	// reachable only behind an exact revision pin - so a caller holding the
	// stage identity cannot bypass that pin.
	if req.StageID != "" && (req.StageID != ver.StageID || (ver.State != credentialStaged && ver.State != credentialRevoked)) {
		return RetireResult{}, ErrCredentialNotStaged
	}
	// Any explicit revision pin must match the version's own revision exactly,
	// including zero.
	if (req.MatchGraphRevision || req.GraphRevision != 0) && req.GraphRevision != ver.GraphRevision {
		return RetireResult{}, ErrGraphRevision
	}
	// Retirement of a bound version - and the idempotent retry of its drain -
	// requires the exact matchGraphRevision pin: a revision sent without the
	// pin flag never authorizes a drain, and revision zero pins a revision-zero
	// version exactly (it can never pin a committed bound version).
	if (ver.State == credentialBound || ver.State == credentialRetired) && (!req.MatchGraphRevision || req.GraphRevision != ver.GraphRevision) {
		return RetireResult{}, ErrGraphRevision
	}
	// A protected stage - one a management probe verified, a committed graph
	// reference confirmed, or a lease still holds - may only be retired behind
	// an exact graph revision match, exactly like a scoped revoke: an unpinned
	// retire must never revoke a live enrollment's stage.
	if ver.State == credentialStaged && (ver.ProbeVerified || ver.graphConfirmed || ver.recovered || len(ver.leases) > 0) &&
		req.StageID == "" && !req.MatchGraphRevision && req.GraphRevision == 0 {
		return RetireResult{}, ErrCredentialNotBound
	}
	switch ver.State {
	case credentialRetired:
		return RetireResult{Info: infoOf(inst, ver), AlreadyDraining: true}, nil
	case credentialRevoked:
		// A previous attempt already revoked this version. Completion is
		// reported only after the tombstone's cleanup is confirmed: the
		// recorded cancellation identities go back to the caller (a probe
		// whose cancellation failed is retried) and the secret deletion is
		// retried - a deletion that still fails keeps the intent pending
		// instead of reporting completion.
		res := RetireResult{Info: infoOf(inst, ver), AlreadyRevoked: true}
		for _, lease := range ver.leases {
			res.CancelledLeases = append(res.CancelledLeases, *lease)
		}
		if err := s.removeSecret(s.instanceDir(req.InstanceID), ver.Version); err != nil {
			// The revoked tombstone stays durable in memory and the manifest;
			// the deletion and the probe cancellation are retried on the next
			// retire call.
			return res, err
		}
		return res, nil
	case credentialStaged:
		// A staged predecessor lost the commit race: no turn can ever hold
		// its lease, only a disposable management probe can. Revoke it and
		// hand the probe leases back for cancellation.
		previous := cloneInstance(inst)
		now := s.now()
		res := RetireResult{AlreadyRevoked: false}
		ver.State = credentialRevoked
		ver.RevokedAt = ptrTime(now)
		for _, lease := range ver.leases {
			res.CancelledLeases = append(res.CancelledLeases, *lease)
		}
		if err := s.saveInstance(inst); err != nil {
			s.instances[req.InstanceID] = previous
			return RetireResult{}, err
		}
		res.Info = infoOf(inst, ver)
		if err := os.Remove(s.secretPath(s.instanceDir(req.InstanceID), ver.Version)); err != nil && !errors.Is(err, os.ErrNotExist) {
			// The durable revocation is final; the revoked tombstone keeps the
			// deletion retryable while access stays denied.
			return res, err
		}
		return res, nil
	case credentialBound:
		previous := cloneInstance(inst)
		ver.State = credentialRetired
		if inst.boundVersion == ver.Version {
			inst.boundVersion = 0
		}
		if err := s.saveInstance(inst); err != nil {
			s.instances[req.InstanceID] = previous
			return RetireResult{}, err
		}
		return RetireResult{Info: infoOf(inst, ver)}, nil
	default:
		return RetireResult{}, ErrCredentialNotBound
	}
}

// AcquireLease takes a generation-scoped lease on a bound version for one
// turn. Retired versions refuse new leases (they only drain existing turns),
// and revoked versions refuse every lease.
func (s *CredentialStore) AcquireLease(req LeaseRequest) (Lease, error) {
	if req.TTL <= 0 || req.TTL > s.maxLease {
		return Lease{}, ErrLeaseTTL
	}
	if strings.TrimSpace(req.Owner) == "" {
		return Lease{}, fmt.Errorf("%w: lease owner is empty", ErrCredentialStore)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Lease{}, ErrCredentialStore
	}
	inst := s.instances[req.InstanceID]
	if inst == nil {
		return Lease{}, ErrCredentialNotFound
	}
	ver := inst.versions[req.Version]
	if ver == nil {
		return Lease{}, ErrCredentialNotFound
	}
	switch ver.State {
	case credentialBound:
	case credentialRetired:
		return Lease{}, ErrCredentialNotBound
	case credentialRevoked:
		return Lease{}, ErrCredentialRevoked
	default:
		return Lease{}, ErrCredentialNotBound
	}
	return s.issueLeaseLocked(inst, ver, req)
}

// AcquireStagedLease leases a staged version for one management probe. The
// caller must present the exact StageID issued by Stage, so only the
// management flow that wrote the secret can verify it before the graph
// commits. A staged lease never serves turns: probes are disposable sessions
// and the version stays staged (unbound) until the gateway binds it.
func (s *CredentialStore) AcquireStagedLease(req LeaseRequest, stageID string) (Lease, error) {
	if req.TTL <= 0 || req.TTL > s.maxLease {
		return Lease{}, ErrLeaseTTL
	}
	if strings.TrimSpace(req.Owner) == "" {
		return Lease{}, fmt.Errorf("%w: lease owner is empty", ErrCredentialStore)
	}
	if strings.TrimSpace(stageID) == "" {
		return Lease{}, fmt.Errorf("%w: staged probes require the stage id", ErrCredentialNotStaged)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return Lease{}, ErrCredentialStore
	}
	inst := s.instances[req.InstanceID]
	if inst == nil {
		return Lease{}, ErrCredentialNotFound
	}
	ver := inst.versions[req.Version]
	if ver == nil {
		return Lease{}, ErrCredentialNotFound
	}
	switch ver.State {
	case credentialStaged:
		if stageID != ver.StageID || ver.recovered || (!ver.ProbeVerified && !ver.graphConfirmed && s.now().Sub(ver.StagedAt) >= s.stagedTTL) {
			return Lease{}, ErrCredentialNotStaged
		}
	case credentialRevoked:
		return Lease{}, ErrCredentialRevoked
	default:
		return Lease{}, ErrCredentialNotBound
	}
	return s.issueLeaseLocked(inst, ver, req)
}

// protectProbedStage persists the handoff from a successful verification
// prompt to the graph writer before the probe releases its lease.
func (s *CredentialStore) protectProbedStage(leaseID, stageID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ver, lease, err := s.findLeaseLocked(leaseID)
	if err != nil {
		return err
	}
	if !s.now().Before(lease.ExpiresAt) {
		return ErrLeaseExpired
	}
	if ver.State != credentialStaged || ver.StageID != stageID {
		return ErrCredentialNotStaged
	}
	inst := cloneInstance(s.instances[lease.InstanceID])
	inst.versions[ver.Version].ProbeVerified = true
	if err := s.saveInstance(inst); err != nil {
		return err
	}
	s.instances[lease.InstanceID] = inst
	return nil
}

// issueLeaseLocked records one lease on a validated version. The caller
// holds s.mu and has already checked the version state and profile.
func (s *CredentialStore) issueLeaseLocked(inst *instanceCredentials, ver *credentialVersion, req LeaseRequest) (Lease, error) {
	if req.ProfileID != "" && ver.ProfileID != req.ProfileID {
		return Lease{}, ErrCredentialProfile
	}
	id, err := randomID()
	if err != nil {
		return Lease{}, err
	}
	now := s.now()
	lease := &Lease{
		ID:         id,
		InstanceID: req.InstanceID,
		Version:    req.Version,
		ProfileID:  ver.ProfileID,
		Owner:      req.Owner,
		Generation: s.generation,
		AcquiredAt: now,
		ExpiresAt:  now.Add(req.TTL),
	}
	ver.leases[id] = lease
	return *lease, nil
}

// RenewLease extends a live lease. Only the owner generation may renew.
func (s *CredentialStore) RenewLease(leaseID string, ttl time.Duration) (Lease, error) {
	if ttl <= 0 || ttl > s.maxLease {
		return Lease{}, ErrLeaseTTL
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ver, lease, err := s.findLeaseLocked(leaseID)
	if err != nil {
		return Lease{}, err
	}
	if ver.State == credentialRevoked {
		return Lease{}, ErrCredentialRevoked
	}
	now := s.now()
	if !now.Before(lease.ExpiresAt) {
		return Lease{}, ErrLeaseExpired
	}
	lease.ExpiresAt = now.Add(ttl)
	return *lease, nil
}

// ReleaseLease releases a lease and garbage-collects a retired version whose
// last lease just drained. It is the manager's confirmation that the owning
// process was actually cancelled and reaped: the only event that clears a
// recorded lease identity - including an expired one reported by Sweep or
// Reconcile - so both the cancellation retry and the delayed reap of the
// version end here.
func (s *CredentialStore) ReleaseLease(leaseID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ver, lease, err := s.findLeaseLocked(leaseID)
	if err != nil {
		return
	}
	delete(ver.leases, leaseID)
	inst := s.instances[lease.InstanceID]
	if inst != nil {
		s.collectDrained(inst, nil)
	}
}

// Secret returns a copy of the secret behind a live lease. The caller owns the
// returned bytes and must zero them after use. Only bound (or draining
// retired) versions with a matching live lease can yield a secret.
func (s *CredentialStore) Secret(leaseID string) ([]byte, CredentialInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil, CredentialInfo{}, ErrCredentialStore
	}
	ver, lease, err := s.findLeaseLocked(leaseID)
	if err != nil {
		return nil, CredentialInfo{}, err
	}
	if !s.now().Before(lease.ExpiresAt) {
		return nil, CredentialInfo{}, ErrLeaseExpired
	}
	if ver.State == credentialRevoked {
		return nil, CredentialInfo{}, ErrCredentialRevoked
	}
	dir := s.instanceDir(lease.InstanceID)
	raw, err := os.ReadFile(s.secretPath(dir, ver.Version))
	if err != nil {
		return nil, CredentialInfo{}, fmt.Errorf("%w: read credential secret: %v", ErrCredentialStore, err)
	}
	inst := s.instances[lease.InstanceID]
	return raw, infoOf(inst, ver), nil
}

// Status reports one instance without exposing secrets.
func (s *CredentialStore) Status(instanceID string) (CredentialStatus, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	inst := s.instances[instanceID]
	if inst == nil {
		return CredentialStatus{}, ErrCredentialNotFound
	}
	return statusOf(inst), nil
}

// StatusAll reports every instance, ordered by instance ID.
func (s *CredentialStore) StatusAll() []CredentialStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.instances))
	for id := range s.instances {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	out := make([]CredentialStatus, 0, len(ids))
	for _, id := range ids {
		out = append(out, statusOf(s.instances[id]))
	}
	return out
}

// Reconcile checks the store against the durable references the gateway holds.
// It removes abandoned stages and unreferenced versions that have no live
// lease, reports references the runner cannot satisfy, and returns leases that
// outlived their TTL so the caller can cancel those turns. An expired lease
// identity is preserved on its version until the manager's cleanup releases
// it (ReleaseLease after the reap): until then every reconcile re-reports it
// and the version's reap is delayed.
func (s *CredentialStore) Reconcile(req ReconcileRequest) (ReconcileResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ReconcileResult{}, ErrCredentialStore
	}
	now := s.now()
	referenced := make(map[string]CredentialReference, len(req.References))
	referencedInstances := make(map[string]bool)
	for _, ref := range req.References {
		referenced[refKey(ref.InstanceID, ref.Version)] = ref
		referencedInstances[ref.InstanceID] = true
	}
	var res ReconcileResult
	ids := make([]string, 0, len(s.instances))
	for id := range s.instances {
		if !req.ReferencesOnly || referencedInstances[id] {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	var persistErr error
	for _, id := range ids {
		inst := cloneInstance(s.instances[id])
		var local ReconcileResult
		removed := make([]credentialMeta, 0)
		versions := make([]uint64, 0, len(inst.versions))
		for v := range inst.versions {
			versions = append(versions, v)
		}
		sort.Slice(versions, func(i, j int) bool { return versions[i] < versions[j] })
		for _, v := range versions {
			ver := inst.versions[v]
			ref, ok := referenced[refKey(id, v)]
			if req.ReferencesOnly && !ok {
				continue
			}
			switch {
			case ver.State == credentialStaged:
				if ok {
					if ref.GraphRevision != ver.GraphRevision || (ref.ProfileID != "" && ref.ProfileID != ver.ProfileID) {
						ver.recovered = true
						ver.graphConfirmed = false
						local.Mismatched = append(local.Mismatched, ref)
					} else {
						ver.recovered = false
						ver.graphConfirmed = true
						local.Retained = append(local.Retained, infoOf(inst, ver))
					}
					continue
				}
				if len(ver.leases) == 0 && (ver.recovered || ver.ProbeVerified || now.Sub(ver.StagedAt) >= s.stagedTTL) {
					// Recovered stages may already be referenced by a committed graph
					// revision. Keep them inaccessible until authoritative reconcile.
					ver.State = credentialRevoked
					ver.RevokedAt = ptrTime(now)
					local.Removed = append(local.Removed, infoOf(inst, ver))
					local.RemovedSecrets++
					removed = append(removed, ver.credentialMeta)
					continue
				}
			case ver.State == credentialRevoked:
				if !ok && len(ver.leases) == 0 {
					local.Removed = append(local.Removed, infoOf(inst, ver))
					removed = append(removed, ver.credentialMeta)
					continue
				}
			default:
				if !ok {
					if len(ver.leases) == 0 {
						ver.State = credentialRevoked
						ver.RevokedAt = ptrTime(now)
						if inst.boundVersion == v {
							inst.boundVersion = 0
						}
						local.Removed = append(local.Removed, infoOf(inst, ver))
						local.RemovedSecrets++
						removed = append(removed, ver.credentialMeta)
						continue
					}
					ver.State = credentialRetired
					if inst.boundVersion == ver.Version {
						inst.boundVersion = 0
					}
					local.Retained = append(local.Retained, infoOf(inst, ver))
					continue
				}
				if (ref.GraphRevision != 0 && ver.GraphRevision != ref.GraphRevision) || (ref.ProfileID != "" && ref.ProfileID != ver.ProfileID) {
					local.Mismatched = append(local.Mismatched, ref)
				}
				local.Retained = append(local.Retained, infoOf(inst, ver))
			}
		}
		for _, ver := range inst.versions {
			if _, ok := referenced[refKey(id, ver.Version)]; req.ReferencesOnly && !ok {
				continue
			}
			for _, lease := range ver.leases {
				// An expired lease is reported, never dropped: the identity stays
				// recorded until the manager's cleanup releases it, so a failed
				// cancellation or reap can be retried, and a version holding an
				// unreleased expired lease is never reaped (delayed reap).
				if !now.Before(lease.ExpiresAt) {
					local.ExpiredLeases = append(local.ExpiredLeases, *lease)
				}
			}
		}
		if err := s.saveInstance(inst); err != nil {
			// Even when persistence fails, expired leases still need cancellation;
			// keep the live instance unchanged until a later reconcile can commit.
			res.ExpiredLeases = append(res.ExpiredLeases, local.ExpiredLeases...)
			persistErr = errors.Join(persistErr, fmt.Errorf("persist credential reconciliation for %q: %w", id, err))
			continue
		}
		s.instances[id] = inst
		res.Removed = append(res.Removed, local.Removed...)
		res.Retained = append(res.Retained, local.Retained...)
		res.Mismatched = append(res.Mismatched, local.Mismatched...)
		res.ExpiredLeases = append(res.ExpiredLeases, local.ExpiredLeases...)
		res.RemovedSecrets += local.RemovedSecrets
		removedOK := make([]uint64, 0, len(removed))
		for _, ver := range removed {
			if err := s.removeSecret(s.instanceDir(id), ver.Version); err != nil {
				// Keep the revoked tombstone in both memory and the manifest so a
				// later reconcile retries deletion instead of acknowledging it lost.
				persistErr = errors.Join(persistErr, fmt.Errorf("remove reconciled credential %q version %d: %w", id, ver.Version, err))
				continue
			}
			removedOK = append(removedOK, ver.Version)
		}
		if len(removedOK) > 0 {
			removedVersions := make(map[uint64]*credentialVersion, len(removedOK))
			for _, version := range removedOK {
				removedVersions[version] = inst.versions[version]
				delete(inst.versions, version)
			}
			if err := s.saveInstance(inst); err != nil {
				persistErr = errors.Join(persistErr, fmt.Errorf("persist reconciled credential cleanup for %q: %w", id, err))
				for version, ver := range removedVersions {
					inst.versions[version] = ver
				}
			} else {
				s.instances[id] = inst
			}
		}
	}
	for key, ref := range referenced {
		found := false
		if inst := s.instances[ref.InstanceID]; inst != nil {
			if ver := inst.versions[ref.Version]; ver != nil && ver.State != credentialRevoked {
				found = true
			}
		}
		if !found {
			res.Missing = append(res.Missing, referenced[key])
		}
	}
	sort.Slice(res.ExpiredLeases, func(i, j int) bool { return res.ExpiredLeases[i].ID < res.ExpiredLeases[j].ID })
	sort.Slice(res.Missing, func(i, j int) bool {
		if res.Missing[i].InstanceID != res.Missing[j].InstanceID {
			return res.Missing[i].InstanceID < res.Missing[j].InstanceID
		}
		return res.Missing[i].Version < res.Missing[j].Version
	})
	return res, persistErr
}

// Sweep expires overdue leases, reclaims stale stages and removes drained
// retired versions. The server calls it periodically. An expired lease is
// reported for cancellation but its identity stays recorded on the version
// until the manager confirms the owning process was actually cancelled and
// reaped (ReleaseLease): until then every sweep re-reports it - a failed
// cancellation is retried - and the version's reap is delayed.
func (s *CredentialStore) Sweep() []Lease {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return nil
	}
	now := s.now()
	var expired []Lease
	for _, live := range s.instances {
		inst := cloneInstance(live)
		var removed []uint64
		var expiredHere []Lease
		for _, ver := range inst.versions {
			for _, lease := range ver.leases {
				// Expired lease identities are preserved until cleanup releases
				// them: deleting the record here would drop the cancellation
				// identity before the manager confirmed the process reap, so a
				// failed cancellation could never be retried and the version
				// could be reaped while its turn still runs.
				if !now.Before(lease.ExpiresAt) {
					expiredHere = append(expiredHere, *lease)
				}
			}
			stageExpired := !ver.ProbeVerified && !ver.graphConfirmed && (!ver.recovered || ver.BridgeStageID) && len(ver.leases) == 0 && now.Sub(ver.StagedAt) >= s.stagedTTL
			if ver.State == credentialStaged && stageExpired {
				ver.State = credentialRevoked
				ver.RevokedAt = ptrTime(now)
				removed = append(removed, ver.Version)
			} else if ver.State == credentialRetired && len(ver.leases) == 0 {
				ver.State = credentialRevoked
				ver.RevokedAt = ptrTime(now)
				removed = append(removed, ver.Version)
			} else if ver.State == credentialRevoked && len(ver.leases) == 0 {
				removed = append(removed, ver.Version)
			}
		}
		if len(removed) > 0 {
			if err := s.saveInstance(inst); err != nil {
				s.log.Warn("unable to persist credential sweep", "instance", inst.instanceID)
				// Cancellation remains mandatory even though this instance's lease
				// cleanup could not be committed to its manifest.
				expired = append(expired, expiredHere...)
				continue
			}
			cleaned := make([]uint64, 0, len(removed))
			for _, v := range removed {
				if err := s.removeSecret(s.instanceDir(inst.instanceID), v); err == nil {
					cleaned = append(cleaned, v)
				} else {
					s.log.Warn("unable to remove revoked credential secret", "instance", inst.instanceID, "version", v, "error", err)
				}
			}
			cleanedVersions := make(map[uint64]*credentialVersion, len(cleaned))
			for _, v := range cleaned {
				cleanedVersions[v] = inst.versions[v]
				delete(inst.versions, v)
			}
			if len(cleaned) > 0 {
				if err := s.saveInstance(inst); err != nil {
					s.log.Warn("unable to persist credential cleanup", "instance", inst.instanceID, "error", err)
					for v, ver := range cleanedVersions {
						inst.versions[v] = ver
					}
				}
			}
		}
		s.instances[inst.instanceID] = inst
		expired = append(expired, expiredHere...)
	}
	sort.Slice(expired, func(i, j int) bool { return expired[i].ID < expired[j].ID })

	return expired
}

// Close marks the store closed. Secrets remain on disk for the next
// generation; only live leases are dropped, and the volume lock is released
// so the next runner process can open the store.
func (s *CredentialStore) Close() error {
	s.mu.Lock()
	s.closed = true
	release := s.releaseLock
	s.releaseLock = nil
	for _, inst := range s.instances {
		for _, ver := range inst.versions {
			ver.leases = map[string]*Lease{}
		}
	}
	s.mu.Unlock()
	if release != nil {
		release()
	}
	return nil
}

// --- internals ------------------------------------------------------------

func (s *CredentialStore) findLeaseLocked(leaseID string) (*credentialVersion, *Lease, error) {
	if s.closed {
		return nil, nil, ErrCredentialStore
	}
	for _, inst := range s.instances {
		for _, ver := range inst.versions {
			if lease, ok := ver.leases[leaseID]; ok {
				if lease.Generation != s.generation {
					return nil, nil, ErrLeaseGeneration
				}
				return ver, lease, nil
			}
		}
	}
	return nil, nil, ErrLeaseNotFound
}

func cloneInstance(inst *instanceCredentials) *instanceCredentials {
	clone := *inst
	clone.versions = make(map[uint64]*credentialVersion, len(inst.versions))
	for id, v := range inst.versions {
		entry := *v
		entry.leases = make(map[string]*Lease, len(v.leases))
		for k, l := range v.leases {
			entry.leases[k] = l
		}
		clone.versions[id] = &entry
	}
	return &clone
}

func (s *CredentialStore) collectDrained(inst *instanceCredentials, keep *credentialVersion) {
	for _, ver := range inst.versions {
		if ver == keep {
			continue
		}
		if ver.State == credentialRetired && len(ver.leases) == 0 {
			s.dropVersion(inst, ver)
		}
	}
}

func (s *CredentialStore) dropVersion(inst *instanceCredentials, ver *credentialVersion) {
	if err := s.removeSecret(s.instanceDir(inst.instanceID), ver.Version); err != nil {
		// The secret could not be erased: keep a revoked tombstone in memory
		// (the manifest still carries the version) so the periodic sweep and
		// the next load retry the deletion instead of dropping an
		// unaccounted secret from the manifest while it lives on disk.
		ver.State = credentialRevoked
		if ver.RevokedAt == nil {
			ver.RevokedAt = ptrTime(s.now())
		}
		return
	}
	if inst.boundVersion == ver.Version {
		inst.boundVersion = 0
	}
	delete(inst.versions, ver.Version)
}

func (s *CredentialStore) removeSecret(dir string, version uint64) error {
	err := os.Remove(s.secretPath(dir, version))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

func (s *CredentialStore) instanceDir(instanceID string) string {
	sum := sha256.Sum256([]byte(instanceID))
	return filepath.Join(s.dir, "i-"+hex.EncodeToString(sum[:12]))
}

func (s *CredentialStore) secretPath(dir string, version uint64) string {
	return filepath.Join(dir, fmt.Sprintf("v%06d.secret", version))
}

func (s *CredentialStore) saveAllLocked() error {
	ids := make([]string, 0, len(s.instances))
	for id := range s.instances {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if err := s.saveInstance(s.instances[id]); err != nil {
			return err
		}
	}
	return nil
}

func (s *CredentialStore) saveInstance(inst *instanceCredentials) error {
	manifest := instanceManifest{
		InstanceID:   inst.instanceID,
		NextVersion:  inst.nextVersion,
		LastBound:    inst.lastBound,
		BoundVersion: inst.boundVersion,
		Versions:     make([]credentialMeta, 0, len(inst.versions)),
	}
	versions := make([]uint64, 0, len(inst.versions))
	for v := range inst.versions {
		versions = append(versions, v)
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] < versions[j] })
	for _, v := range versions {
		manifest.Versions = append(manifest.Versions, inst.versions[v].credentialMeta)
	}
	raw, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return fmt.Errorf("%w: encode credential manifest: %v", ErrCredentialStore, err)
	}
	dir := s.instanceDir(inst.instanceID)
	if err := os.MkdirAll(dir, credentialDirPerm); err != nil {
		return fmt.Errorf("%w: create instance credential directory: %v", ErrCredentialStore, err)
	}
	return writeFileAtomic(filepath.Join(dir, "state.json"), raw)
}

func infoOf(inst *instanceCredentials, ver *credentialVersion) CredentialInfo {
	info := CredentialInfo{StageID: ver.StageID,
		InstanceID:       inst.instanceID,
		ProfileID:        ver.ProfileID,
		Version:          ver.Version,
		State:            ver.State,
		GraphRevision:    ver.GraphRevision,
		AuthMethod:       ver.AuthMethod,
		Fingerprint:      ver.Fingerprint,
		RunnerGeneration: ver.RunnerGeneration,
		StagedAt:         ver.StagedAt,
		BoundAt:          ver.BoundAt,
		RevokedAt:        ver.RevokedAt,
		Leases:           len(ver.leases),
	}
	return info
}

func statusOf(inst *instanceCredentials) CredentialStatus {
	versions := make([]uint64, 0, len(inst.versions))
	for v := range inst.versions {
		versions = append(versions, v)
	}
	sort.Slice(versions, func(i, j int) bool { return versions[i] < versions[j] })
	status := CredentialStatus{InstanceID: inst.instanceID, BoundVersion: inst.boundVersion}
	for _, v := range versions {
		status.Versions = append(status.Versions, infoOf(inst, inst.versions[v]))
	}
	return status
}

func secretFingerprint(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:8])
}

func writeSecretFile(path string, secret []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, credentialFilePerm)
	if err != nil {
		return fmt.Errorf("%w: create credential secret: %v", ErrCredentialStore, err)
	}
	if err := f.Chmod(credentialFilePerm); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: restrict credential secret: %v", ErrCredentialStore, err)
	}
	if _, err := f.Write(secret); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: write credential secret: %v", ErrCredentialStore, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: sync credential secret: %v", ErrCredentialStore, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: close credential secret: %v", ErrCredentialStore, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: publish credential secret: %v", ErrCredentialStore, err)
	}
	syncDir(filepath.Dir(path))
	return nil
}

func writeFileAtomic(path string, payload []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, credentialFilePerm)
	if err != nil {
		return fmt.Errorf("%w: create credential manifest: %v", ErrCredentialStore, err)
	}
	if err := f.Chmod(credentialFilePerm); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: restrict credential manifest: %v", ErrCredentialStore, err)
	}
	if _, err := f.Write(payload); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: write credential manifest: %v", ErrCredentialStore, err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: sync credential manifest: %v", ErrCredentialStore, err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: close credential manifest: %v", ErrCredentialStore, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: publish credential manifest: %v", ErrCredentialStore, err)
	}
	syncDir(filepath.Dir(path))
	return nil
}

func syncDir(dir string) {
	d, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = d.Sync()
	_ = d.Close()
}

func refKey(instanceID string, version uint64) string {
	return fmt.Sprintf("%s#%d", instanceID, version)
}

func randomID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("%w: generate lease id: %v", ErrCredentialStore, err)
	}
	return hex.EncodeToString(buf), nil
}

func ptrTime(t time.Time) *time.Time { return &t }
