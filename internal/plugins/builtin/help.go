// Package builtin provides the compile-time MVP commands and automation
// plugins registered into plugins.Registry.
package builtin

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/inipew/orvex/internal/plugins"
	"github.com/inipew/orvex/internal/runtime"
)

const (
	// MaxHelpQueryBytes bounds the command query accepted by help.
	MaxHelpQueryBytes = 64
	// MaxHelpSuggestions bounds the number of fuzzy-matched suggestions.
	MaxHelpSuggestions = 3
	// MaxHelpEditDistance bounds the Levenshtein distance for fuzzy suggestions.
	MaxHelpEditDistance = 2
	// MaxHelpOutputBytes bounds help response size below Telegram's message limit.
	MaxHelpOutputBytes = 3500
)

const truncatedSuffix = "\n... (truncated)"

// NewCorePlugin constructs the compile-time core plugin (help).
func NewCorePlugin(reg *plugins.Registry, policyStore runtime.PolicyStore) (plugins.PluginDef, error) {
	if reg == nil {
		return plugins.PluginDef{}, errors.New("builtin: registry must not be nil")
	}
	if policyStore == nil {
		return plugins.PluginDef{}, errors.New("builtin: policyStore must not be nil")
	}

	return plugins.PluginDef{
		Name:           "core",
		Description:    "Core command discovery and help",
		DefaultEnabled: true,
		Protected:      true,
		Commands: []plugins.CommandDef{
			{
				Name:        "help",
				Aliases:     []string{"h"},
				Description: "List enabled/authorized commands or show command usage and fuzzy suggestions",
				Usage:       "help [command]",
				Hidden:      false,
				Policy: runtime.CommandPolicy{
					Name:          "help",
					AllowedScopes: runtime.ScopeAll,
					Public:        true,
				},
				Handler: func(c *runtime.CommandContext) error {
					return handleHelp(c, reg, policyStore)
				},
			},
		},
	}, nil
}

func handleHelp(c *runtime.CommandContext, reg *plugins.Registry, policyStore runtime.PolicyStore) error {
	if c == nil || c.Responder == nil {
		return errors.New("builtin: invalid command context")
	}

	isOwner := c.SenderID == c.SelfID && c.SelfID > 0
	isSudo := false
	if !isOwner {
		ok, err := policyStore.IsSudoUser(c.Ctx, c.SenderID)
		if err == nil {
			isSudo = ok
		}
		// Fail closed on store errors: isSudo remains false.
	}

	var query string
	if len(c.Args) > 0 {
		query = strings.ToLower(strings.TrimSpace(c.Args[0]))
	}
	if len(query) > MaxHelpQueryBytes {
		_, err := c.Responder.EditOrReply(c.Ctx, "Query too long (max 64 bytes). Usage: help [command]")
		return err
	}

	if query == "" {
		return replyCommandList(c, reg, policyStore, isOwner, isSudo)
	}

	if res, ok := reg.LookupCommand(query); ok {
		if isCommandAuthorized(c.Ctx, res, isOwner, isSudo, policyStore) {
			_, err := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(formatCommandDetail(res)))
			return err
		}
	}

	suggestions := fuzzySuggest(c.Ctx, query, reg, policyStore, isOwner, isSudo)
	var b strings.Builder
	fmt.Fprintf(&b, "Unknown command: %s", query)
	if len(suggestions) > 0 {
		b.WriteString("\nDid you mean: ")
		b.WriteString(strings.Join(suggestions, ", "))
	} else {
		b.WriteString("\nUse help to list available commands.")
	}
	_, err := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(b.String()))
	return err
}

func replyCommandList(
	c *runtime.CommandContext,
	reg *plugins.Registry,
	policyStore runtime.PolicyStore,
	isOwner, isSudo bool,
) error {
	all := reg.ListCommands()
	visible := make([]plugins.ResolvedCommand, 0, len(all))
	for _, cmd := range all {
		if cmd.Command.Hidden {
			continue
		}
		if isCommandAuthorized(c.Ctx, cmd, isOwner, isSudo, policyStore) {
			visible = append(visible, cmd)
		}
	}

	if len(visible) == 0 {
		_, err := c.Responder.EditOrReply(c.Ctx, "No commands available.")
		return err
	}

	var b strings.Builder
	b.WriteString("Available commands:")
	for _, cmd := range visible {
		b.WriteByte('\n')
		b.WriteString(cmd.Command.Name)
		if len(cmd.Command.Aliases) > 0 {
			fmt.Fprintf(&b, " (%s)", strings.Join(cmd.Command.Aliases, ", "))
		}
		if cmd.Command.Description != "" {
			fmt.Fprintf(&b, " - %s", cmd.Command.Description)
		}
	}
	_, err := c.Responder.EditOrReply(c.Ctx, truncateHelpOutput(b.String()))
	return err
}

func isCommandAuthorized(
	ctx context.Context,
	cmd plugins.ResolvedCommand,
	isOwner, isSudo bool,
	policyStore runtime.PolicyStore,
) bool {
	if !cmd.Enabled {
		return false
	}
	if isOwner {
		return true
	}
	if cmd.Command.Policy.OwnerOnly {
		return false
	}
	if cmd.Command.Policy.Public {
		return true
	}
	if !isSudo {
		return false
	}
	allowed, err := policyStore.IsSudoCommandAllowed(ctx, cmd.Command.Name)
	if err != nil {
		return false
	}
	return allowed
}

func formatCommandDetail(res plugins.ResolvedCommand) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Command: %s", res.Command.Name)
	if len(res.Command.Aliases) > 0 {
		fmt.Fprintf(&b, "\nAliases: %s", strings.Join(res.Command.Aliases, ", "))
	}
	if res.Command.Description != "" {
		fmt.Fprintf(&b, "\nDescription: %s", res.Command.Description)
	}
	if res.Command.Usage != "" {
		fmt.Fprintf(&b, "\nUsage: %s", res.Command.Usage)
	}
	if len(res.Command.Flags) > 0 {
		b.WriteString("\nFlags:")
		for _, f := range res.Command.Flags {
			kind := "string"
			if f.Kind == runtime.FlagBool {
				kind = "bool"
			}
			if f.Short != "" {
				fmt.Fprintf(&b, "\n  --%s, -%s (%s)", f.Name, f.Short, kind)
			} else {
				fmt.Fprintf(&b, "\n  --%s (%s)", f.Name, kind)
			}
		}
	}
	return b.String()
}

type fuzzyCandidate struct {
	name     string
	distance int
}

func fuzzySuggest(
	ctx context.Context,
	query string,
	reg *plugins.Registry,
	policyStore runtime.PolicyStore,
	isOwner, isSudo bool,
) []string {
	all := reg.ListCommands()
	candidates := make([]fuzzyCandidate, 0)
	for _, cmd := range all {
		if cmd.Command.Hidden {
			continue
		}
		if !isCommandAuthorized(ctx, cmd, isOwner, isSudo, policyStore) {
			continue
		}

		bestDist := levenshteinBounded(query, cmd.Command.Name, MaxHelpEditDistance)
		for _, alias := range cmd.Command.Aliases {
			d := levenshteinBounded(query, alias, MaxHelpEditDistance)
			if bestDist < 0 || (d >= 0 && d < bestDist) {
				bestDist = d
			}
		}
		if bestDist >= 0 && bestDist <= MaxHelpEditDistance {
			candidates = append(candidates, fuzzyCandidate{
				name:     cmd.Command.Name,
				distance: bestDist,
			})
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].distance != candidates[j].distance {
			return candidates[i].distance < candidates[j].distance
		}
		return candidates[i].name < candidates[j].name
	})

	if len(candidates) > MaxHelpSuggestions {
		candidates = candidates[:MaxHelpSuggestions]
	}
	out := make([]string, len(candidates))
	for i, cand := range candidates {
		out[i] = cand.name
	}
	return out
}

// levenshteinBounded returns the Levenshtein edit distance between a and b if
// it is <= maxDist, or -1 otherwise.
func levenshteinBounded(a, b string, maxDist int) int {
	ra := []rune(a)
	rb := []rune(b)
	if len(ra) > len(rb) {
		ra, rb = rb, ra
	}
	if len(rb)-len(ra) > maxDist {
		return -1
	}

	prev := make([]int, len(ra)+1)
	curr := make([]int, len(ra)+1)
	for i := range prev {
		prev[i] = i
	}
	for j := 1; j <= len(rb); j++ {
		curr[0] = j
		rowMin := curr[0]
		for i := 1; i <= len(ra); i++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			del := prev[i] + 1
			ins := curr[i-1] + 1
			sub := prev[i-1] + cost
			m := del
			if ins < m {
				m = ins
			}
			if sub < m {
				m = sub
			}
			curr[i] = m
			if m < rowMin {
				rowMin = m
			}
		}
		if rowMin > maxDist {
			return -1
		}
		prev, curr = curr, prev
	}
	if prev[len(ra)] > maxDist {
		return -1
	}
	return prev[len(ra)]
}

func truncateHelpOutput(s string) string {
	if len(s) <= MaxHelpOutputBytes {
		return s
	}
	limit := MaxHelpOutputBytes - len(truncatedSuffix)
	if limit < 0 {
		limit = 0
	}
	for limit > 0 && !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit] + truncatedSuffix
}
