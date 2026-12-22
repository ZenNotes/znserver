package vault

import (
	"encoding/json"
	"strings"
)

// Which side of an aliased [[a|b]] wikilink names the note (ZenNotes#1189).
// `target-alias`, the default, is Obsidian's [[note|label]]; `alias-target` is
// the [[label|note]] that GitLab and Gollum wikis write, for a vault that is
// also published as one of those wikis. An embed (![[file|300]]) keeps its
// file first in both orders: what follows its pipe is a size or caption.
//
// The order belongs to the vault, so it is vault.json's `links.wikilinkOrder`,
// stored only when it is not the default. Mirrors
// packages/shared-domain/src/wikilink-order.ts and wikilinkTargetSpan in
// wikilink-rename.ts in the desktop repo, held to the shared
// wikilink-order.json examples: change both together.
const (
	wikilinkOrderTargetAlias = "target-alias"
	wikilinkOrderAliasTarget = "alias-target"
)

// normalizeLinkSettings keeps `links` only when the order is not the default,
// so an untouched vault.json never grows the key.
func normalizeLinkSettings(value *LinkSettings) *LinkSettings {
	if value == nil || value.WikilinkOrder != wikilinkOrderAliasTarget {
		return nil
	}
	return &LinkSettings{WikilinkOrder: wikilinkOrderAliasTarget}
}

// wikilinkOrderOf is the order in effect for a vault's settings.
func wikilinkOrderOf(settings VaultSettings) string {
	if normalizeLinkSettings(settings.Links) != nil {
		return wikilinkOrderAliasTarget
	}
	return wikilinkOrderTargetAlias
}

// wikilinkOrder is the vault's order as vault.json says it now; a vault.json
// that cannot be read reads as the default.
func (v *Vault) wikilinkOrder() string {
	settings, err := v.GetSettings()
	if err != nil {
		return wikilinkOrderTargetAlias
	}
	return wikilinkOrderOf(settings)
}

// wikilinkTargetSpan is where the side of [[ ... ]] inner text that names the
// note starts and ends, in bytes: before the pipe in the default order, after
// it in `alias-target`. An embed keeps its file first, and a link without a
// pipe is all note. A table's escaped pipe (`\|`) stays outside the span.
func wikilinkTargetSpan(content, order string, embed bool) (int, int) {
	aliasStart := wikiAliasStart(content)
	if aliasStart < 0 {
		return 0, len(content)
	}
	if order == wikilinkOrderAliasTarget && !embed {
		return aliasStart + strings.IndexByte(content[aliasStart:], '|') + 1, len(content)
	}
	return 0, aliasStart
}

// UnmarshalJSON reads `links` leniently and with exact keys, for the reasons
// TemplateFolderSettings does: a malformed value is the default order, never a
// vault.json that fails to load.
func (s *LinkSettings) UnmarshalJSON(data []byte) error {
	*s = LinkSettings{}
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &fields) != nil {
		return nil
	}
	var order string
	if json.Unmarshal(fields["wikilinkOrder"], &order) == nil {
		s.WikilinkOrder = order
	}
	return nil
}
