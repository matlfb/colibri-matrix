package connector

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"maunium.net/go/mautrix/bridgev2/commands"
)

// Choosing what comes into Matrix, like the Discord bridge's guild bridging:
//   spaces                         lists your Spaces, numbered
//   channels <space>               lists a Space's channels, numbered, ✅ = bridged
//   bridge <space> <n…|all>        brings channels in ("all" also brings new ones)
//   unbridge <space> <n…|all>      takes them out (nothing changes on Colibri)
// <space> is a number from `spaces` or part of the Space's name.

var helpSection = commands.HelpSection{Name: "Colibri Spaces", Order: 25}

var cmdSpaces = &commands.FullHandler{
	Func: fnSpaces,
	Name: "spaces",
	Help: commands.HelpMeta{
		Section:     helpSection,
		Description: "List your Colibri Spaces and how many of their channels are bridged.",
	},
	RequiresLogin: true,
}

var cmdChannels = &commands.FullHandler{
	Func: fnChannels,
	Name: "channels",
	Help: commands.HelpMeta{
		Section:     helpSection,
		Description: "List a Space's channels, numbered. ✅ marks the bridged ones.",
		Args:        "<_space number or name_>",
	},
	RequiresLogin: true,
}

var cmdBridge = &commands.FullHandler{
	Func: fnBridge,
	Name: "bridge",
	Help: commands.HelpMeta{
		Section:     helpSection,
		Description: "Bring a whole Space into Matrix (new channels too), or only some of its channels.",
		Args:        "<_space_> [_channel numbers, e.g. 1 3 5-7_]",
	},
	RequiresLogin: true,
}

var cmdUnbridge = &commands.FullHandler{
	Func: fnUnbridge,
	Name: "unbridge",
	Help: commands.HelpMeta{
		Section:     helpSection,
		Description: "Take a whole Space, or some of its channels, out of Matrix. Nothing changes on Colibri.",
		Args:        "<_space_> [_channel numbers_]",
	},
	RequiresLogin: true,
}

func loginClient(ce *commands.Event) *ColibriClient {
	login := ce.User.GetDefaultLogin()
	if login == nil {
		ce.Reply("You're not signed in. Send `login` first.")
		return nil
	}
	cl, ok := login.Client.(*ColibriClient)
	if !ok || !cl.IsLoggedIn() {
		ce.Reply("Your Colibri connection isn't ready yet. Try again in a moment.")
		return nil
	}
	return cl
}

func fnSpaces(ce *commands.Event) {
	cl := loginClient(ce)
	if cl == nil {
		return
	}
	spaces, err := cl.fetchSpaces(ce.Ctx)
	if err != nil {
		ce.Reply("Couldn't list your Spaces: %v", err)
		return
	}
	if len(spaces) == 0 {
		ce.Reply("You're not in any Colibri Space yet.")
		return
	}
	meta := cl.meta()
	var b strings.Builder
	b.WriteString("Your Colibri Spaces:\n\n")
	for i, s := range spaces {
		state := "not bridged"
		if sel := meta.Spaces[s.DID]; sel != nil {
			if sel.All {
				state = "**all channels**"
				if len(sel.Excluded) > 0 {
					state += fmt.Sprintf(" but %d", len(sel.Excluded))
				}
			} else if len(sel.Channels) > 0 {
				state = fmt.Sprintf("**%d** channel%s", len(sel.Channels), plural(len(sel.Channels)))
			}
		}
		fmt.Fprintf(&b, "%d. %s — %s\n", i+1, s.Name, state)
	}
	b.WriteString("\nNext: `bridge <name or number>` for a whole Space, or `channels <name or number>` to pick channels.")
	ce.Reply(b.String())
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// norm makes names comparable: lowercase letters and digits only ("Dear Diary," = "deardiary").
func norm(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// splitSpaceArgs finds the Space named at the start of args (its name may have several words)
// and returns it with the remaining args.
func splitSpaceArgs(ce *commands.Event, cl *ColibriClient, args []string) (*SpaceInfo, []string) {
	spaces, err := cl.fetchSpaces(ce.Ctx)
	if err != nil {
		ce.Reply("Couldn't list your Spaces: %v", err)
		return nil, nil
	}
	for n := len(args); n >= 1; n-- {
		key := norm(strings.Join(args[:n], " "))
		for _, s := range spaces {
			if key != "" && (norm(s.Name) == key || norm(s.Handle) == key) {
				return s, args[n:]
			}
		}
	}
	space := findSpaceIn(ce, spaces, args[0])
	return space, args[1:]
}

// findSpace resolves a number from `spaces` or part of a Space's name.
func findSpace(ce *commands.Event, cl *ColibriClient, arg string) *SpaceInfo {
	spaces, err := cl.fetchSpaces(ce.Ctx)
	if err != nil {
		ce.Reply("Couldn't list your Spaces: %v", err)
		return nil
	}
	return findSpaceIn(ce, spaces, arg)
}

func findSpaceIn(ce *commands.Event, spaces []*SpaceInfo, arg string) *SpaceInfo {
	if n, err := strconv.Atoi(arg); err == nil {
		if n < 1 || n > len(spaces) {
			ce.Reply("There's no Space %d. Send `spaces` to see the list.", n)
			return nil
		}
		return spaces[n-1]
	}
	var found []*SpaceInfo
	for _, s := range spaces {
		if strings.EqualFold(s.Name, arg) || strings.EqualFold(s.Handle, arg) {
			return s
		}
		if norm(arg) != "" && strings.Contains(norm(s.Name), norm(arg)) {
			found = append(found, s)
		}
	}
	switch len(found) {
	case 1:
		return found[0]
	case 0:
		ce.Reply("No Space matches %q. Send `spaces` to see the list.", arg)
	default:
		ce.Reply("Several Spaces match %q: use the number from `spaces`.", arg)
	}
	return nil
}

func fnChannels(ce *commands.Event) {
	if len(ce.Args) == 0 {
		ce.Reply("Usage: `channels <space number or name>`")
		return
	}
	cl := loginClient(ce)
	if cl == nil {
		return
	}
	space := findSpace(ce, cl, strings.Join(ce.Args, " "))
	if space == nil {
		return
	}
	chans, err := cl.fetchChannels(ce.Ctx, space.DID)
	if err != nil {
		ce.Reply("Couldn't list the channels: %v", err)
		return
	}
	sel := cl.meta().Spaces[space.DID]
	spaceName := strings.ToLower(space.Name)
	var b strings.Builder
	fmt.Fprintf(&b, "Channels of **%s**", space.Name)
	if sel != nil && sel.All {
		b.WriteString(" (all bridged, new ones too)")
	}
	b.WriteString(":\n\n")
	category := "\x00"
	for i, ch := range chans {
		if ch.CategoryName != category {
			category = ch.CategoryName
			if category != "" {
				fmt.Fprintf(&b, "\n**%s**\n", category)
			}
		}
		mark := "▫️"
		if sel.Has(ch.Ref) {
			mark = "✅"
		}
		kind := ""
		if ch.Type == "voice" {
			kind = " 🔊"
		}
		fmt.Fprintf(&b, "%s %d. %s%s\n", mark, i+1, ch.Name, kind)
	}
	fmt.Fprintf(&b, "\nNext: `bridge %s` for all of them, or `bridge %s %s` for some (names or numbers).", spaceName, spaceName, exampleNames(chans))
	ce.Reply(b.String())
}

// pickChannels reads channel numbers ("1 3 5-7", "1,3") and channel names ("general",
// "dear diary") into indexes from 1 to len(chans). A name may have several words.
func pickChannels(args []string, chans []*ChannelInfo) ([]int, error) {
	var out []int
	add := func(n int) {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	for i := 0; i < len(args); {
		matched := false
		for j := len(args); j > i && !matched; j-- {
			key := norm(strings.Join(args[i:j], " "))
			if key == "" {
				continue
			}
			for n, ch := range chans {
				if norm(ch.Name) == key {
					add(n + 1)
					i, matched = j, true
					break
				}
			}
		}
		if matched {
			continue
		}
		nums, err := parseNumbers(args[i:i+1], len(chans))
		if err != nil {
			return nil, fmt.Errorf("there's no channel called %q", args[i])
		}
		for _, n := range nums {
			add(n)
		}
		i++
	}
	return out, nil
}

// parseNumbers reads "1 3 5-7" (or "1,3") into indexes from 1 to max.
func parseNumbers(args []string, max int) ([]int, error) {
	var out []int
	for _, arg := range args {
		for _, part := range strings.FieldsFunc(arg, func(r rune) bool { return r == ',' }) {
			from, to, isRange := strings.Cut(part, "-")
			a, err := strconv.Atoi(from)
			if err != nil {
				return nil, fmt.Errorf("%q isn't a channel number", part)
			}
			b := a
			if isRange {
				if b, err = strconv.Atoi(to); err != nil {
					return nil, fmt.Errorf("%q isn't a range of channel numbers", part)
				}
			}
			if a > b {
				a, b = b, a
			}
			for n := a; n <= b; n++ {
				if n < 1 || n > max {
					return nil, fmt.Errorf("there's no channel %d", n)
				}
				if !slices.Contains(out, n) {
					out = append(out, n)
				}
			}
		}
	}
	return out, nil
}

func fnBridge(ce *commands.Event) {
	changeSelection(ce, true)
}

func fnUnbridge(ce *commands.Event) {
	changeSelection(ce, false)
}

func changeSelection(ce *commands.Event, add bool) {
	verb := "bridge"
	if !add {
		verb = "unbridge"
	}
	if len(ce.Args) == 0 {
		ce.Reply("Usage: `%s <space> [channel numbers | all]`", verb)
		return
	}
	cl := loginClient(ce)
	if cl == nil {
		return
	}
	space, rest := splitSpaceArgs(ce, cl, ce.Args)
	if space == nil {
		return
	}
	if len(rest) == 0 {
		// `bridge 2` alone: the whole Space, like the Space toggle of the Discord bridge.
		rest = []string{"all"}
	}
	spaceArg := ce.Args[0]
	chans, err := cl.fetchChannels(ce.Ctx, space.DID)
	if err != nil {
		ce.Reply("Couldn't list the channels: %v", err)
		return
	}
	meta := cl.meta()
	sel := meta.Spaces[space.DID]
	if sel == nil {
		sel = &SpaceSelection{}
		meta.Spaces[space.DID] = sel
	}
	sel.Name = space.Name
	before := map[string]bool{}
	for _, ch := range chans {
		before[ch.Ref] = sel.Has(ch.Ref)
	}

	all := len(rest) == 1 && strings.EqualFold(rest[0], "all")
	var picked []*ChannelInfo
	if all {
		picked = chans
	} else {
		nums, err := pickChannels(rest, chans)
		if err != nil {
			ce.Reply("%s. Send `channels %s` to see them.", capitalize(err.Error()), spaceArg)
			return
		}
		for _, n := range nums {
			picked = append(picked, chans[n-1])
		}
	}

	switch {
	case add && all:
		sel.All, sel.Channels, sel.Excluded = true, nil, nil
	case !add && all:
		sel.All, sel.Channels, sel.Excluded = false, nil, nil
	case add:
		for _, ch := range picked {
			if sel.All {
				sel.Excluded = slices.DeleteFunc(sel.Excluded, func(r string) bool { return r == ch.Ref })
			} else if !slices.Contains(sel.Channels, ch.Ref) {
				sel.Channels = append(sel.Channels, ch.Ref)
			}
		}
	default:
		for _, ch := range picked {
			if sel.All {
				if !slices.Contains(sel.Excluded, ch.Ref) {
					sel.Excluded = append(sel.Excluded, ch.Ref)
				}
			} else {
				sel.Channels = slices.DeleteFunc(sel.Channels, func(r string) bool { return r == ch.Ref })
			}
		}
	}
	empty := !sel.All && len(sel.Channels) == 0
	if empty {
		delete(meta.Spaces, space.DID)
	}
	if err := cl.UserLogin.Save(ce.Ctx); err != nil {
		ce.Reply("Couldn't save the change: %v", err)
		return
	}

	var added, removed []string
	for _, ch := range chans {
		now := sel.Has(ch.Ref)
		if empty {
			now = false
		}
		switch {
		case now && !before[ch.Ref]:
			added = append(added, ch.Name)
			cl.queueChannel(ce.Ctx, ch)
		case !now && before[ch.Ref]:
			removed = append(removed, ch.Name)
			cl.leaveChannel(ce.Ctx, ch.Ref)
		}
	}
	if len(added) > 0 {
		cl.queueSpace(ce.Ctx, space.DID)
	}
	if empty {
		cl.leaveSpace(ce.Ctx, space.DID)
	}

	var b strings.Builder
	if len(added) > 0 {
		fmt.Fprintf(&b, "Bridging %s from **%s**: the rooms appear in a moment, with recent history.", strings.Join(added, ", "), space.Name)
	}
	if len(removed) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		fmt.Fprintf(&b, "Removed %s from Matrix. Nothing changed on Colibri.", strings.Join(removed, ", "))
	}
	if add && all {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("New channels of this Space will be bridged too.")
	}
	if b.Len() == 0 {
		b.WriteString("Nothing to change.")
	}
	ce.Reply(b.String())
}

func capitalize(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// exampleNames gives two channel names for the hint after `channels`.
func exampleNames(chans []*ChannelInfo) string {
	var names []string
	for _, ch := range chans {
		if ch.Type != "voice" && len(names) < 2 {
			names = append(names, strings.ToLower(ch.Name))
		}
	}
	if len(names) == 0 {
		return "1 2"
	}
	return strings.Join(names, " ")
}
