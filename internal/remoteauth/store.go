package remoteauth

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"
)

var ErrMissing = errors.New("authorization record not found")

// Records live in the authorization database. Bearer secrets are used only
// through their hashed keys; a grant's revocation invalidates its token family.
type Record struct {
	Kind, ClientID, ClientName, Redirect, Challenge, State, Resource, Scope string
	Redirects                                                               []string
	BrowserHash, GoogleVerifier, GoogleNonce                                string
	Email, Subject, Family                                                  string
	Expires                                                                 time.Time
	Used, Revoked                                                           bool
}

type Transaction interface {
	Get(string) (Record, error)
	Put(string, Record) error
	Delete(string) error
}

type Store interface {
	Update(context.Context, func(Transaction) error) error
}

func hash(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}
