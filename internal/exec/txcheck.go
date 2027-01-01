package exec

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/mr-tron/base58"

	"copytrade/internal/solana"
)

const (
	systemProgram  = "11111111111111111111111111111111"
	budgetProgram  = "ComputeBudget111111111111111111111111111111"
	tokenProgram   = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
	token22Program = "TokenzQdBNbLqP5VEhdkAS6EPFLC1PHnBqCXEpPxuEb"
)

// checkTx refuses a tx from the builder APIs that doesn't look like order o for
// owner, before we sign it: another fee payer or signer, the wrong token, a
// durable nonce (it would never expire, so a retry could double the trade), a
// takeover of our accounts, or far more SOL or priority fee than the order needs.
// shortcut: only top-level instructions are seen, not what the swap programs do
// inside; simulate and compare balances if the builders stop being trusted.
func (l *Live) checkTx(tx *solana.Tx, o Order, owner string) error {
	if len(tx.AccountKeys) == 0 || base58.Encode(tx.AccountKeys[0]) != owner {
		return errors.New("fee payer is not our wallet")
	}
	if tx.RequiredSigs != 1 || tx.NumSigs != 1 {
		return fmt.Errorf("wants %d signers, not just ours", tx.RequiredSigs)
	}
	ins, lookups, err := tx.Instructions()
	if err != nil {
		return err
	}
	mint, err := base58.Decode(o.Mint)
	if err != nil || len(mint) != 32 {
		return fmt.Errorf("bad mint %q", o.Mint)
	}
	found := lookups > 0 // the mint may sit in a lookup table, which we don't read
	for _, k := range tx.AccountKeys {
		found = found || bytes.Equal(k, mint)
	}
	if !found {
		return errors.New("does not touch the token we asked for")
	}

	var moved, unitPrice, unitLimit float64
	defaultLimit := 0.0
	for _, in := range ins {
		prog, d := base58.Encode(in.Program), in.Data
		defaultLimit = min(defaultLimit+200_000, 1_400_000) // the chain's, when the tx sets none
		switch prog {
		case systemProgram:
			if len(d) < 4 {
				return errors.New("bad system instruction")
			}
			at := 4 // where the lamports are
			switch binary.LittleEndian.Uint32(d) {
			case 1, 10:
				return errors.New("gives an account to another program")
			case 4:
				return errors.New("uses a durable nonce, so it would never expire")
			case 0, 2, 11: // create account, transfer, transfer with seed
			case 3: // create with seed: base key, seed length, seed, lamports
				if len(d) < 44 {
					return errors.New("bad system instruction")
				}
				n := binary.LittleEndian.Uint64(d[36:])
				if n > 32 {
					return errors.New("bad system instruction")
				}
				at = 44 + int(n)
			default:
				continue
			}
			if len(d) < at+8 {
				return errors.New("bad system instruction")
			}
			moved += float64(binary.LittleEndian.Uint64(d[at:])) / solana.LamportsPerSol
		case budgetProgram:
			switch {
			case len(d) == 5 && d[0] == 2:
				unitLimit = float64(binary.LittleEndian.Uint32(d[1:]))
			case len(d) == 9 && d[0] == 3:
				unitPrice = float64(binary.LittleEndian.Uint64(d[1:]))
			}
		case tokenProgram, token22Program:
			if len(d) == 0 {
				return errors.New("bad token instruction")
			}
			switch d[0] {
			case 4, 6, 13: // approve, set authority, approve checked
				return errors.New("gives someone else control of our tokens")
			case 9: // close account: [account, where its SOL goes, owner]
				if len(in.Accounts) < 2 || in.Accounts[1] != 0 {
					return errors.New("closes a token account into another wallet")
				}
			}
		}
	}

	if unitLimit == 0 {
		unitLimit = defaultLimit
	}
	prio := unitPrice * unitLimit / 1e6 / solana.LamportsPerSol
	if limit := 3*max(l.PriorityFee, l.JitoTipSol) + 0.002; prio > limit {
		return fmt.Errorf("priority fee %.4f SOL is over %.4f", prio, limit)
	}
	// A buy may wrap its whole max spend; a sell only pays rent, tip and builder fee.
	limit := o.SolIn*(1+l.SlippagePct/100) + l.JitoTipSol + 0.02
	if o.Side == "sell" {
		limit = 0.02*o.State.Price()*o.Tokens + l.JitoTipSol + 0.05
	}
	if moved > limit {
		return fmt.Errorf("moves %.4f SOL out, over %.4f", moved, limit)
	}
	return nil
}
