package utils

// Function index: L9 GenerateRandomString L28 GenerateToken

import (
	"crypto/rand"
)

func GenerateRandomString(length int) string {
	const charset = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz"
	const n = byte(len(charset))                       // 62
	const threshold = byte(256 - (256 % len(charset))) // 248

	out := make([]byte, length)
	for used := 0; used < length; {
		tail := out[used:]
		rand.Read(tail)
		for _, b := range tail {
			if b < threshold {
				out[used] = charset[b%n]
				used++
			}
		}
	}
	return string(out)
}

func GenerateToken() string {
	return GenerateRandomString(22)
}
