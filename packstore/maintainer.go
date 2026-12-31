package packstore

import (
	"errors"
	"sync"
	"time"
)

// MaintainerOptions configures reusable physical maintenance.
type MaintainerOptions struct {
	Limits      Limits
	Coordinator *Coordinator
	Store       StoreOptions
}

// Maintainer owns physical repair, pack, unpack, and repack lifecycle work.
type Maintainer struct {
	// Sweep bounds are protected by the maintenance lease and process-local.
	verifiedThrough IndexEntry
	verificationEnd IndexEntry
	// looseSkips remembers loose members that packing could not use, so
	// they cannot make later passes ready to seal. Same protection as above.
	looseSkips           map[Hash]looseRejection
	catalog              Catalog
	layout               Layout
	limits               Limits
	coordinator          *Coordinator
	store                *Store
	filesystem           *FilesystemBackend
	packedSourcePinLimit int
	openVerificationPin  identityPinOpener
	openIdentityPin      identityPinOpener
	beforeCandidatePath  func(int)
	// verificationClock times MaxVerifyDuration; tests replace it per Maintainer.
	verificationClock func() time.Time
	// frameVerifiers holds idle *frameVerifier values built for limits.
	frameVerifiers sync.Pool
}

// NewMaintainer constructs a lifecycle engine over an application catalog.
func NewMaintainer(catalog Catalog, layout Layout, opts MaintainerOptions) (*Maintainer, error) {
	if catalog == nil {
		return nil, errors.New("packstore: catalog is nil")
	}
	if opts.Limits == (Limits{}) {
		opts.Limits = DefaultLimits()
	}
	if err := validateLimits(opts.Limits); err != nil {
		return nil, err
	}
	if opts.Coordinator == nil {
		opts.Coordinator = NewCoordinator()
	}
	opts.Store.Limits = opts.Limits
	store, err := NewStore(catalog, layout, opts.Store)
	if err != nil {
		return nil, err
	}
	return &Maintainer{
		catalog: catalog, layout: layout, limits: opts.Limits, coordinator: opts.Coordinator,
		store: store, filesystem: store.filesystem,
		packedSourcePinLimit: defaultPackedSourcePinLimit(opts.Limits.PackEntries),
		openVerificationPin:  openLooseMaintenanceVerificationPin,
		openIdentityPin:      openLooseIdentityPin,
		verificationClock:    time.Now,
	}, nil
}

func (m *Maintainer) acquireFrameVerifier() *frameVerifier {
	if cached := m.frameVerifiers.Get(); cached != nil {
		return cached.(*frameVerifier)
	}
	return newFrameVerifier(m.limits)
}

// releaseFrameVerifier detaches the last frame, so that an idle verifier keeps
// no file or frame alive. A decoder that cannot be reset is dropped.
func (m *Maintainer) releaseFrameVerifier(v *frameVerifier) {
	if v.decoder != nil && v.decoder.Reset(nil) != nil {
		return
	}
	m.frameVerifiers.Put(v)
}

// Store returns the shared mixed reader owned by this maintainer.
func (m *Maintainer) Store() *Store { return m.store }

// Close releases cached readers.
func (m *Maintainer) Close() error { return m.store.Close() }
