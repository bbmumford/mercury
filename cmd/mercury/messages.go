// Copyright (c) 2026 Brandon Miller-Mumford.
// Licensed under the MIT License; see LICENSE.

//go:build wails

package main

import (
	"time"

	minerva_messaging "github.com/bbmumford/minerva/messaging"
)

// decryptedHistory returns conv's History with each message's Body read
// through DecryptBody, sent and received alike (the Conversation keeps the
// plaintext of its own sent messages and of the ratchet messages it
// opened, so every call reads the same text). A message that does not open
// gets an empty Body, never its ciphertext.
func decryptedHistory(conv *minerva_messaging.Conversation) []minerva_messaging.Message {
	msgs := conv.History(time.Time{})
	for i := range msgs {
		plain, err := conv.DecryptBody(&msgs[i])
		if err != nil {
			plain = nil
		}
		msgs[i].Body = plain
	}
	return msgs
}
