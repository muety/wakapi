package utils

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestComparePassword_EmptyOrShortHash(t *testing.T) {
	// users created via oidc have no local password
	assert.NotPanics(t, func() {
		assert.False(t, ComparePassword("", "secret", "pepper"))
		assert.False(t, ComparePassword("$2a$", "secret", "pepper"))
	})
}

func TestComparePassword_Argon2IdAndBcrypt(t *testing.T) {
	argon, err := HashArgon2Id("secret", "pepper")
	assert.Nil(t, err)
	assert.True(t, ComparePassword(argon, "secret", "pepper"))
	assert.False(t, ComparePassword(argon, "wrong", "pepper"))

	bcryptHash, err := HashBcrypt("secret", "pepper")
	assert.Nil(t, err)
	assert.True(t, ComparePassword(bcryptHash, "secret", "pepper"))
	assert.False(t, ComparePassword(bcryptHash, "wrong", "pepper"))
}
