package app

import (
	"crypto/sha256"
	"errors"
	"github.com/fernet/fernet-go"
	"strings"
)

const secretPrefix = "enc:v1:"

func (s *Server) EncryptSecret(value string) (string, error) {
	if value == "" || strings.HasPrefix(value, secretPrefix) {
		return value, nil
	}
	d := sha256.Sum256([]byte(s.Config.SecretKey))
	k := fernet.Key(d)
	token, err := fernet.EncryptAndSign([]byte(value), &k)
	if err != nil {
		return "", err
	}
	return secretPrefix + string(token), nil
}
func (s *Server) DecryptSecret(value string) (string, error) {
	if !strings.HasPrefix(value, secretPrefix) {
		return value, nil
	}
	d := sha256.Sum256([]byte(s.Config.SecretKey))
	k := fernet.Key(d)
	v := fernet.VerifyAndDecrypt([]byte(strings.TrimPrefix(value, secretPrefix)), 0, []*fernet.Key{&k})
	if v == nil {
		return "", errors.New("stored secret could not be decrypted with the configured SECRET_KEY")
	}
	return string(v), nil
}
