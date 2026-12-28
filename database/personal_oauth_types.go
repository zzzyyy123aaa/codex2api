package database

import (
	"errors"
	"time"
)

const (
	PersonalActive        = "active"
	PersonalRestricted    = "restricted"
	PersonalDisabled      = "disabled"
	PersonalSigningOut    = "signing_out"
	PersonalSignedOut     = "signed_out"
	PersonalSuccess       = "success"
	PersonalUnknown       = "unknown"
	PersonalInvalidGrant  = "invalid_grant"
	PersonalInvalidClient = "invalid_client"
	PersonalUnsent        = "unsent"
)

var (
	ErrPersonalConflict = errors.New("personal OAuth: version, binding or identity conflict")
	ErrPersonalBusy     = errors.New("personal OAuth: refresh in progress")
	ErrPersonalTooEarly = errors.New("personal OAuth: too early to refresh")
	ErrPersonalInactive = errors.New("personal OAuth: session inactive")
	ErrPersonalKey      = errors.New("personal OAuth: key or sealed credential invalid")
	ErrPersonalTicket   = errors.New("personal OAuth: invalid or expired transfer")
	ErrPersonalStorage  = errors.New("personal OAuth: storage failure")
)

// PersonalKeys keeps the stable RT fingerprint key separate from versioned
// encryption keys. Rotate by retaining old versions until Rewrap completes.
type PersonalKeys struct {
	Current     string
	Keys        map[string][]byte
	Fingerprint []byte
}

// PersonalGrant and PersonalTicket may only be encoded on the authenticated
// private import channel. Never include either in admin views or audit events.
type PersonalGrant struct {
	Issuer, ClientID, Subject                 string
	AccessToken, RefreshToken, IDToken, Scope string
	ExpiresAt, EarliestRefreshAt              time.Time
}

type PersonalSession struct {
	PersonalGrant                                `json:"-"`
	Owner, HostID, RegistrationID, Label, State  string
	Version, Generation, Round, SelectionVersion int64
	Selected, Refreshing, Uncertain              bool
	RefreshStartedAt                             time.Time
}

type PersonalTicket struct {
	ID, Owner, HostID, RegistrationID, Secret string
	Version                                   int64
	ExpiresAt                                 time.Time
}

type PersonalReceipt struct {
	ID, RegistrationID, Status string
	Version                    int64
}

func (PersonalGrant) String() string    { return "[personal OAuth grant]" }
func (PersonalTicket) String() string   { return "[personal OAuth ticket]" }
func (PersonalKeys) String() string     { return "[personal OAuth keys]" }
func (PersonalGrant) GoString() string  { return "[personal OAuth grant]" }
func (PersonalTicket) GoString() string { return "[personal OAuth ticket]" }
func (PersonalKeys) GoString() string   { return "[personal OAuth keys]" }

type PersonalVault struct {
	db                         *DB
	owner, environment, hostID string
	keys                       PersonalKeys
	now                        func() time.Time
}

func (v *PersonalVault) Owner() string  { return v.owner }
func (*PersonalVault) String() string   { return "[personal OAuth vault]" }
func (*PersonalVault) GoString() string { return "[personal OAuth vault]" }
func (v *PersonalVault) HostID() string { return v.hostID }
func (v *PersonalVault) Shared() bool   { return v.db.Driver() == "postgres" }
