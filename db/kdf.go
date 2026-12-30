package db

// PBKDF2SHA256 derives a key with PBKDF2-HMAC-SHA256 (RFC 2898). It is shared
// by the encrypted credential store and the full backup envelope.
func PBKDF2SHA256(password, salt []byte, iter, keyLen int) []byte {
	return pbkdf2SHA256(password, salt, iter, keyLen)
}
