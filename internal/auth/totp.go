package auth

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"time"
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// ParseTOTPSecret reads a base32 secret, spaces and case ignored.
func ParseTOTPSecret(s string) ([]byte, error) {
	s = strings.ToUpper(strings.ReplaceAll(strings.TrimRight(strings.TrimSpace(s), "="), " ", ""))
	k, err := b32.DecodeString(s)
	if err != nil || len(k) < 10 {
		return nil, errors.New("the TOTP secret isn't base32 of 10 bytes or more")
	}
	return k, nil
}

// TOTPCode is RFC 6238's 6-digit code for a 30-second step.
func TOTPCode(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	m := hmac.New(sha1.New, secret)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	n := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%06d", n%1_000_000)
}

// freshTOTP is the code for now, waiting first for the next step when this
// one has under 5 seconds left, so the broker sees it before it lapses.
func freshTOTP(secret []byte, now func() time.Time, sleep func(time.Duration)) string {
	t := now()
	if left := 30 - t.Unix()%30; left < 5 {
		sleep(time.Duration(left)*time.Second + 200*time.Millisecond)
		t = now()
	}
	return TOTPCode(secret, t.Unix()/30)
}
