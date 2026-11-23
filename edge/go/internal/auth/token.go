package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"math"
	"strings"

	"osi-edge/internal/jsvalue"
)

const sessionLifetimeMs = 7 * 24 * 60 * 60 * 1000

func Issue(secret string, userID, username, claims jsvalue.Value, nowMs int64) (string, error) {
	payload := jsvalue.Obj(
		jsvalue.Property("userId", jsvalue.Num(userID.ToNumber())),
		jsvalue.Property("username", username.OrEmpty().TrimmedString()),
		jsvalue.Property("iat", jsvalue.Num(float64(nowMs))),
		jsvalue.Property("exp", jsvalue.Num(float64(nowMs+sessionLifetimeMs))),
	)
	for _, claim := range claims.Fields {
		payload.Set(claim)
	}
	body, err := jsvalue.Stringify(payload)
	if err != nil {
		return "", err
	}
	part := base64.RawURLEncoding.EncodeToString(body)
	return part + "." + sign(secret, part), nil
}

func sign(secret, part string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(part))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

type Session struct {
	UserID   float64
	Username jsvalue.Value
}

type AuthError struct {
	Status  int
	Message string
}

func VerifyBearer(header string, nowMs int64, resolveSecret func() (string, error)) (Session, *AuthError) {
	if !strings.HasPrefix(header, "Bearer ") {
		return Session{}, &AuthError{401, "Unauthorized"}
	}
	parts := strings.Split(jsvalue.Trim(header[7:]), ".")
	invalid := &AuthError{401, "Invalid token"}
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return Session{}, invalid
	}
	secret, err := resolveSecret()
	if err != nil {
		return Session{}, &AuthError{500, err.Error()}
	}
	if !hmac.Equal([]byte(parts[1]), []byte(sign(secret, parts[0]))) {
		return Session{}, invalid
	}
	payload, err := DecodeTokenPart(parts[0])
	if err != nil {
		return Session{}, invalid
	}
	userID := payload.Get("userId").ToNumber()
	username := payload.Get("username").OrEmpty().TrimmedString()
	exp := payload.Get("exp").ToNumber()
	if math.IsNaN(userID) || math.IsInf(userID, 0) || !username.Truthy() {
		return Session{}, invalid
	}
	if exp != 0 && float64(nowMs) > exp {
		return Session{}, &AuthError{401, "Token expired"}
	}
	return Session{UserID: userID, Username: username}, nil
}

func DecodeTokenPart(part string) (jsvalue.Value, error) {
	// Node accepts both base64 alphabets and ignores foreign characters.
	part, _, _ = strings.Cut(part, "=")
	part = strings.Map(func(r rune) rune {
		switch {
		case r == '+':
			return '-'
		case r == '/':
			return '_'
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return -1
		}
	}, part)
	if len(part)%4 == 1 {
		part = part[:len(part)-1]
	}
	body, err := base64.RawURLEncoding.DecodeString(part)
	if err != nil {
		return jsvalue.Value{}, err
	}
	return jsvalue.Parse(body)
}
