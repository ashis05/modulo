package secrets

import (
	"fmt"
	"strings"

	"filippo.io/age"
)

// AgeIdentity returns the agent's age identity: the same 32-byte Curve25519
// private key as the sealed-box keypair, in age's X25519 form. Pre-release
// snapshots are encrypted to its recipient and only this agent can
// read them back; nothing a user holds can. The private key is never printed.
func (k *Keypair) AgeIdentity() (*age.X25519Identity, error) {
	id, err := age.ParseX25519Identity(bech32Encode("age-secret-key-", k.priv[:]))
	if err != nil {
		return nil, fmt.Errorf("derive age identity: %w", err)
	}
	return id, nil
}

// AgeIdentity is Keypair.AgeIdentity of the service's key.
func (s *Service) AgeIdentity() (*age.X25519Identity, error) { return s.keys.AgeIdentity() }

const bech32Charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"

func bech32Polymod(values []byte) uint32 {
	gen := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	chk := uint32(1)
	for _, v := range values {
		top := chk >> 25
		chk = (chk&0x1ffffff)<<5 ^ uint32(v)
		for i := 0; i < 5; i++ {
			if (top>>uint(i))&1 == 1 {
				chk ^= gen[i]
			}
		}
	}
	return chk
}

// bech32Encode encodes data under hrp (BIP 173) and returns it in upper case,
// which is how age writes secret keys.
func bech32Encode(hrp string, data []byte) string {
	// 8-bit groups to 5-bit groups, padded with zeros.
	var five []byte
	acc, bits := uint32(0), 0
	for _, b := range data {
		acc = acc<<8 | uint32(b)
		bits += 8
		for bits >= 5 {
			bits -= 5
			five = append(five, byte(acc>>uint(bits))&31)
		}
	}
	if bits > 0 {
		five = append(five, byte(acc<<uint(5-bits))&31)
	}
	exp := make([]byte, 0, len(hrp)*2+1)
	for i := 0; i < len(hrp); i++ {
		exp = append(exp, hrp[i]>>5)
	}
	exp = append(exp, 0)
	for i := 0; i < len(hrp); i++ {
		exp = append(exp, hrp[i]&31)
	}
	values := append(append(exp, five...), 0, 0, 0, 0, 0, 0)
	mod := bech32Polymod(values) ^ 1
	var sb strings.Builder
	sb.WriteString(hrp)
	sb.WriteByte('1')
	for _, v := range five {
		sb.WriteByte(bech32Charset[v])
	}
	for i := 0; i < 6; i++ {
		sb.WriteByte(bech32Charset[(mod>>uint(5*(5-i)))&31])
	}
	return strings.ToUpper(sb.String())
}
