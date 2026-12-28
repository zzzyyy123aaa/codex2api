package database

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
)

type personalSealed struct {
	key, at, rt, id string
	fingerprint     sql.NullString
}

func copyPersonalKeys(keys PersonalKeys) (PersonalKeys, error) {
	zero := make([]byte, 32)
	if len(keys.Keys[keys.Current]) != 32 || len(keys.Fingerprint) != 32 || bytes.Equal(keys.Fingerprint, zero) {
		return PersonalKeys{}, ErrPersonalKey
	}
	out := PersonalKeys{Current: keys.Current, Keys: map[string][]byte{}, Fingerprint: bytes.Clone(keys.Fingerprint)}
	for id, key := range keys.Keys {
		if !personalText(id, 64) || len(key) != 32 || bytes.Equal(key, zero) || bytes.Equal(key, keys.Fingerprint) {
			return PersonalKeys{}, ErrPersonalKey
		}
		out.Keys[id] = bytes.Clone(key)
	}
	return out, nil
}

func (v *PersonalVault) digest(domain string, fields ...string) string {
	mac := hmac.New(sha256.New, v.keys.Fingerprint)
	data, _ := json.Marshal(append([]string{"personal-oauth-v1", domain}, fields...))
	mac.Write(data)
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (v *PersonalVault) aead(key string) (cipher.AEAD, error) {
	block, err := aes.NewCipher(v.keys.Keys[key])
	if err != nil {
		return nil, ErrPersonalKey
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, ErrPersonalKey
	}
	return aead, nil
}

// Bind the credential to both identity and authorization metadata. Typed
// JSON array fields avoid ambiguity when issuer, subject, etc. contain ':'.
func (s *PersonalSession) aad(key, field string) []byte {
	data, _ := json.Marshal([]any{"chatgpt_direct-v1", key, s.Owner, s.HostID, s.RegistrationID, s.Generation,
		s.Issuer, s.ClientID, s.Subject, s.Scope, personalTime(s.ExpiresAt), personalTime(s.EarliestRefreshAt),
		s.State, s.Round, personalTime(s.RefreshStartedAt), s.Uncertain, s.Label, s.Version, field})
	return data
}

func (v *PersonalVault) seal(s PersonalSession) (personalSealed, error) {
	if s.State == PersonalSignedOut {
		// No ciphertext or RT fingerprint survives logout. Authenticate the
		// registration retained for reauthorization independently of AEAD keys.
		return personalSealed{key: v.signedOutCheck(&s)}, nil
	}
	key := v.keys.Current
	aead, err := v.aead(key)
	if err != nil {
		return personalSealed{}, err
	}
	encrypt := func(field, value string) string {
		ciphertext := aead.Seal(nil, nil, []byte(value), s.aad(key, field))
		return base64.RawURLEncoding.EncodeToString(ciphertext)
	}
	sealed := personalSealed{key: key, at: encrypt("access_token", s.AccessToken), rt: encrypt("refresh_token", s.RefreshToken), id: encrypt("id_token", s.IDToken)}
	if s.RefreshToken != "" {
		sealed.fingerprint = sql.NullString{Valid: true, String: v.digest("refresh-token", s.RefreshToken)}
	}
	return sealed, nil
}

func (v *PersonalVault) signedOutCheck(s *PersonalSession) string {
	return v.digest("signed-out", v.environment, string(s.aad("", "identity")))
}

func (v *PersonalVault) open(s *PersonalSession, sealed personalSealed) error {
	if s.State == PersonalSignedOut {
		// Old unsigned tombstones fail closed: their subject and client ID
		// cannot safely serve as an existing reauthorization target.
		if !hmac.Equal([]byte(sealed.key), []byte(v.signedOutCheck(s))) ||
			sealed.at != "" || sealed.rt != "" || sealed.id != "" || sealed.fingerprint.Valid {
			return ErrPersonalKey
		}
		return nil
	}
	aead, err := v.aead(sealed.key)
	if err != nil {
		return err
	}
	for _, f := range []struct {
		field, data string
		target      *string
	}{
		{"access_token", sealed.at, &s.AccessToken},
		{"refresh_token", sealed.rt, &s.RefreshToken},
		{"id_token", sealed.id, &s.IDToken},
	} {
		data, err := base64.RawURLEncoding.Strict().DecodeString(f.data)
		if err != nil {
			return ErrPersonalKey
		}
		plain, err := aead.Open(nil, nil, data, s.aad(sealed.key, f.field))
		if err != nil {
			return ErrPersonalKey
		}
		*f.target = string(plain)
		clear(plain)
	}
	if sealed.fingerprint.Valid != (s.RefreshToken != "") ||
		(sealed.fingerprint.Valid && !hmac.Equal([]byte(sealed.fingerprint.String), []byte(v.digest("refresh-token", s.RefreshToken)))) {
		return ErrPersonalKey
	}
	return nil
}
