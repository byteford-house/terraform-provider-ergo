package provider

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
)

// managedChannelModes are the channel modes the modes attribute can hold: the
// ones without an argument in SupportedChannelModes of irc/modes/modes.go at
// v2.19.3. The modes with an argument (b e I k l f) and the per-user modes
// (q a o h v) are not part of it; the latter are account_modes.
const managedChannelModes = "CEMRUimnstu"

// channelFlagSet returns the managed modes among the letters. The server's
// MODE answer can hold more (+k and +l carry an argument and are not managed).
func channelFlagSet(letters string) map[rune]bool {
	set := map[rune]bool{}
	for _, r := range letters {
		if strings.ContainsRune(managedChannelModes, r) {
			set[r] = true
		}
	}
	return set
}

func sortedRunes(set map[rune]bool) []rune {
	return slices.Sorted(maps.Keys(set))
}

// canonicalModes is the form the provider keeps in the state: a + and the
// letters in ascending order.
func canonicalModes(set map[rune]bool) string {
	return "+" + string(sortedRunes(set))
}

// diffModes returns the letters to add to and to remove from have to get want.
func diffModes(have, want map[rune]bool) (add, remove string) {
	for _, r := range sortedRunes(want) {
		if !have[r] {
			add += string(r)
		}
	}
	for _, r := range sortedRunes(have) {
		if !want[r] {
			remove += string(r)
		}
	}
	return add, remove
}

// checkModes validates the modes attribute: "+" and managed letters in
// ascending order without repeats, the form the server's answer is turned
// into, so that what was configured is also what is read back.
func checkModes(s string) error {
	if !strings.HasPrefix(s, "+") || len(s) < 2 {
		return errors.New(`must be a + and at least one mode letter, for example "+nt"`)
	}
	var prev rune
	for _, r := range s[1:] {
		if !strings.ContainsRune(managedChannelModes, r) {
			return fmt.Errorf("%q is not a channel mode the provider manages; the letters are %q (modes that take an argument are not supported)", r, managedChannelModes)
		}
		if r <= prev {
			return fmt.Errorf("write the letters in ascending order without repeats, as %q", canonicalModes(channelFlagSet(s[1:])))
		}
		prev = r
	}
	return nil
}

type channelModesValidator struct{}

func (channelModesValidator) Description(context.Context) string {
	return `a + and channel mode letters of "` + managedChannelModes + `" in ascending order, for example "+nt"`
}

func (v channelModesValidator) MarkdownDescription(ctx context.Context) string {
	return v.Description(ctx)
}

func (channelModesValidator) ValidateString(_ context.Context, req validator.StringRequest, resp *validator.StringResponse) {
	if req.ConfigValue.IsNull() || req.ConfigValue.IsUnknown() {
		return
	}
	if err := checkModes(req.ConfigValue.ValueString()); err != nil {
		resp.Diagnostics.AddAttributeError(req.Path, "Invalid channel modes", err.Error())
	}
}

// amodeChange is one CS AMODE command: change is "+o", "-v" and so on.
type amodeChange struct {
	account string
	change  string
}

// diffAccountModes returns the CS AMODE commands that turn the persistent
// modes in have (keys folded to lower case, as the server lists them) into
// want (keys as configured). An account that has one mode can only have one:
// a new mode replaces it. The founder is special: the server lists it with +q
// from the day the channel is registered, so it is not removed, and it goes
// back to +q when it was given another mode and the configuration drops it.
func diffAccountModes(founder string, have, want map[string]string) []amodeChange {
	wantFolded := map[string]string{}
	spelling := map[string]string{}
	for account, mode := range want {
		folded := strings.ToLower(account)
		wantFolded[folded] = mode
		spelling[folded] = account
	}

	var changes []amodeChange
	for _, account := range slices.Sorted(maps.Keys(wantFolded)) {
		if have[account] != wantFolded[account] {
			changes = append(changes, amodeChange{account: spelling[account], change: "+" + wantFolded[account]})
		}
	}
	for _, account := range slices.Sorted(maps.Keys(have)) {
		if _, wanted := wantFolded[account]; wanted {
			continue
		}
		if strings.EqualFold(account, founder) {
			if have[account] != "q" {
				changes = append(changes, amodeChange{account: account, change: "+q"})
			}
			continue
		}
		changes = append(changes, amodeChange{account: account, change: "-" + have[account]})
	}
	return changes
}

// stateAccountModes turns the server's list into the value of account_modes:
// the founder's own +q is left out unless the configuration manages the
// founder, and an account keeps the spelling it has in prior.
func stateAccountModes(have map[string]string, founder string, prior map[string]string) map[string]string {
	spelling := map[string]string{}
	for account := range prior {
		spelling[strings.ToLower(account)] = account
	}
	_, founderManaged := spelling[strings.ToLower(founder)]

	out := map[string]string{}
	for account, mode := range have {
		if strings.EqualFold(account, founder) && mode == "q" && !founderManaged {
			continue
		}
		name := account
		if s, ok := spelling[account]; ok {
			name = s
		}
		out[name] = mode
	}
	return out
}
