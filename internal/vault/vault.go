package vault

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"io/fs"
	"log"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// AssetsDir is the canonical top-level folder for assets; attachements/_assets
	// are recognized legacy dirs. Asset migration runs on the desktop (#185).
	AssetsDir             = "assets"
	PrimaryAttachmentsDir = "attachements"
	internalVaultDir      = ".zennotes"
	vaultSettingsFile     = "vault.json"
	noteMetaCacheFile     = "note-meta-cache-v1.json"
	noteCommentsDir       = "comments"
	noteCommentsSuffix    = ".comments.json"
	noteMetaReadLimit     = 64
	// Version 7 added aliases and Markdown links, 9 reads every form of `aliases`.
	// The desktop app writes the same file and owns versions 6 and 8: a number both
	// use would let either trust notes the other read its own way.
	noteMetaCacheVersion = 9
	// formDirSuffix marks a database folder (`<Name>.base/`), a self-contained
	// folder holding data.csv, schema.json, and record-page notes. Databases are
	// a desktop-only feature; the server hides these folders (it neither serves
	// the grid nor exposes the internals as loose notes/assets).
	formDirSuffix = ".base"
)

// isFormDirName reports whether a folder name marks a database folder.
func isFormDirName(name string) bool {
	return strings.HasSuffix(strings.ToLower(name), formDirSuffix)
}

// excalidrawExt marks a standalone Excalidraw drawing — the native Excalidraw
// JSON scene format. Drawings are a first-class file type alongside Markdown
// notes: listed in the sidebar (not as assets) and opened in a dedicated editor.
const excalidrawExt = ".excalidraw"

// isExcalidrawName reports whether a filename is an Excalidraw drawing.
func isExcalidrawName(name string) bool {
	return strings.EqualFold(filepath.Ext(name), excalidrawExt)
}

// noteExt returns the on-disk extension for a note-like file, preserving
// `.excalidraw` for drawings and defaulting to `.md` otherwise. Rename/move/
// duplicate use it so a drawing never silently becomes a Markdown note.
func noteExt(name string) string {
	if isExcalidrawName(name) {
		return excalidrawExt
	}
	return ".md"
}

// emptyExcalidrawJSON mirrors emptyExcalidrawDocument() in
// packages/shared-domain/src/excalidraw.ts (JSON.stringify, 2-space indent).
const emptyExcalidrawJSON = `{
  "type": "excalidraw",
  "version": 2,
  "source": "zennotes",
  "elements": [],
  "appState": {},
  "files": {}
}`

// ErrAssetTooLarge is returned when an asset upload exceeds the
// vault's MaxAssetBytes limit.
var ErrAssetTooLarge = errors.New("asset exceeds maximum size")

var legacyAttachmentsDirs = []string{PrimaryAttachmentsDir, "_assets"}
var reservedRootNames = map[string]struct{}{
	string(FolderInbox):   {},
	string(FolderQuick):   {},
	string(FolderArchive): {},
	string(FolderTrash):   {},
	AssetsDir:             {},
	PrimaryAttachmentsDir: {},
	internalVaultDir:      {},
}

// reservedNonSystemRootNames is the subset of reservedRootNames that stays
// reserved however the system folders are remapped: asset dirs and our own
// internal dir are never user note folders, while `inbox`/`archive`/… are
// reserved only while a system folder actually resolves there (see
// SystemFolderForDirName). Mirrors RESERVED_NON_SYSTEM_ROOT_NAMES in
// apps/desktop/src/main/vault.ts.
var reservedNonSystemRootNames = map[string]struct{}{
	AssetsDir:             {},
	PrimaryAttachmentsDir: {},
	internalVaultDir:      {},
}

var validFolderIconIDs = map[FolderIconID]struct{}{
	"folder":     {},
	"bolt":       {},
	"tray":       {},
	"archive":    {},
	"trash":      {},
	"book":       {},
	"bookmark":   {},
	"calendar":   {},
	"briefcase":  {},
	"tag":        {},
	"document":   {},
	"sparkle":    {},
	"code":       {},
	"user":       {},
	"star":       {},
	"heart":      {},
	"link":       {},
	"lightbulb":  {},
	"flask":      {},
	"graduation": {},
	"music":      {},
	"image":      {},
	"palette":    {},
	"terminal":   {},
	"wrench":     {},
	"globe":      {},
	"map":        {},
	"chart":      {},
	"home":       {},
}

// validFolderColorIDs mirrors the FolderColorId presets in
// packages/bridge-contract/src/ipc.ts. (#379)
var validFolderColorIDs = map[FolderColorID]struct{}{
	"red":    {},
	"orange": {},
	"amber":  {},
	"green":  {},
	"teal":   {},
	"sky":    {},
	"blue":   {},
	"indigo": {},
	"violet": {},
	"pink":   {},
}

func init() {
	for _, dir := range legacyAttachmentsDirs {
		reservedRootNames[dir] = struct{}{}
		reservedNonSystemRootNames[dir] = struct{}{}
	}
}

func shouldHidePrimaryRootName(name string, hidden map[string]struct{}) bool {
	_, skip := hidden[name]
	return skip
}

// hiddenPrimaryRootNames returns the directory names skipped while walking the
// vault root in `root` primary mode, where the root itself is the inbox: the
// asset dirs, our internal dir, and the RESOLVED directory of every other
// system folder. A default name whose folder has been remapped away (`quick/`
// once quick lives in `Fast/`) is an ordinary user folder and must not be
// hidden. Mirrors hiddenPrimaryRootNames in apps/desktop/src/main/vault.ts.
func hiddenPrimaryRootNames(settings VaultSettings) map[string]struct{} {
	names := map[string]struct{}{}
	for name := range reservedNonSystemRootNames {
		names[name] = struct{}{}
	}
	for _, folder := range []NoteFolder{FolderQuick, FolderArchive, FolderTrash} {
		names[resolveFolderPath(folder, settings.SystemFolderPaths)] = struct{}{}
	}
	return names
}

// Vault encapsulates all operations against a filesystem vault root.
// It is concurrency-safe at the public-method level; internally most
// ops do a short RW-lock dance around mutating operations.
type Vault struct {
	root          string
	fileMode      fs.FileMode
	dirMode       fs.FileMode
	maxAssetBytes int64
	mu            sync.RWMutex
	searchCacheMu sync.Mutex
	searchCache   *textSearchCache
	metaCacheMu   sync.Mutex
	metaCache     map[string]noteMetaCacheEntry
	metaCacheLoad bool
	metaCacheGen  uint64
	// settingsMu guards settingsCache only. GetSettings never takes v.mu (and
	// is called with v.mu already held), so the lock order is always v.mu
	// first, settingsMu second, and never the reverse.
	settingsMu    sync.Mutex
	settingsCache *cachedVaultSettings
	// pending counts delayed background writers, currently the note-meta
	// cache snapshot, so Close can drain them before a caller removes the
	// vault directory. Windows refuses to delete a directory a writer is
	// still creating files in.
	pending sync.WaitGroup
	// sync is the offline-copy protocol's store (.zennotes/sync/), nil until
	// a client first uses the protocol. Guarded by mu, like the files.
	sync          *syncStore
	maxSyncText   int64
	syncRetention time.Duration
}

// Close waits for background writers such as the delayed note-meta cache
// snapshot. The vault remains usable afterwards; Close only drains.
func (v *Vault) Close() {
	v.pending.Wait()
}

// cachedVaultSettings is a parsed vault.json plus the identity of the bytes it
// was parsed from.
type cachedVaultSettings struct {
	settings VaultSettings
	modTime  time.Time
	size     int64
}

// Options tunes vault filesystem permissions and limits. Zero values
// fall back to a private-by-default profile (0o600 / 0o700, 50 MiB).
type Options struct {
	FileMode      fs.FileMode
	DirMode       fs.FileMode
	MaxAssetBytes int64
	// MaxNoteBytes is the largest text file the sync protocol carries, the
	// same limit a note write has (10 MiB when zero).
	MaxNoteBytes int64
	// SyncLogRetention is how long the sync change log keeps a change (90
	// days when zero).
	SyncLogRetention time.Duration
}

type textSearchFile struct {
	abs      string
	relPosix string
	title    string
	folder   NoteFolder
}

type textSearchCandidate struct {
	match     TextSearchMatch
	lineLower string
}

type textSearchCache struct {
	signature  uint64
	candidates []textSearchCandidate
}

type noteMetaCacheEntry struct {
	mtimeMs float64
	size    int64
	meta    NoteMeta
}

type persistedNoteMetaCache struct {
	Version int                      `json:"version"`
	Entries []persistedNoteMetaEntry `json:"entries"`
}

type persistedNoteMetaEntry struct {
	Path    string   `json:"path"`
	MtimeMs float64  `json:"mtimeMs"`
	Size    int64    `json:"size"`
	Meta    NoteMeta `json:"meta"`
}

func mtimeMs(info fs.FileInfo) float64 {
	return float64(info.ModTime().UnixNano()) / 1_000_000
}

func sameMtimeMs(a, b float64) bool {
	return math.Abs(a-b) < 0.001
}

func (v *Vault) noteMetaCachePath() string {
	return filepath.Join(v.root, internalVaultDir, noteMetaCacheFile)
}

func (v *Vault) invalidateNoteMetaCache() {
	v.metaCacheMu.Lock()
	v.metaCache = map[string]noteMetaCacheEntry{}
	v.metaCacheLoad = false
	v.metaCacheGen++
	v.metaCacheMu.Unlock()
}

func (v *Vault) invalidateTextSearchCache() {
	v.searchCacheMu.Lock()
	v.searchCache = nil
	v.searchCacheMu.Unlock()
	v.invalidateNoteMetaCache()
}

func New(root string, opts Options) (*Vault, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	if opts.FileMode == 0 {
		opts.FileMode = 0o600
	}
	if opts.DirMode == 0 {
		opts.DirMode = 0o700
	}
	if opts.MaxAssetBytes <= 0 {
		opts.MaxAssetBytes = 50 << 20
	}
	if opts.MaxNoteBytes <= 0 {
		opts.MaxNoteBytes = 10 << 20
	}
	if opts.SyncLogRetention <= 0 {
		opts.SyncLogRetention = DefaultSyncLogRetention
	}
	if err := os.MkdirAll(abs, opts.DirMode); err != nil {
		return nil, err
	}
	v := &Vault{
		root:          abs,
		fileMode:      opts.FileMode,
		dirMode:       opts.DirMode,
		maxAssetBytes: opts.MaxAssetBytes,
		metaCache:     map[string]noteMetaCacheEntry{},
		maxSyncText:   opts.MaxNoteBytes,
		syncRetention: opts.SyncLogRetention,
	}
	if err := v.EnsureLayout(); err != nil {
		return nil, err
	}
	v.syncOpen()
	return v, nil
}

func (v *Vault) Root() string {
	return v.root
}

// Info describes the vault as the clients name it: its display name from
// vault.json when it has one (#692), else the folder name. Reads through the
// settings cache, so it costs one stat once the file has been parsed.
func (v *Vault) Info() VaultInfo {
	name := filepath.Base(v.root)
	if settings, err := v.GetSettings(); err == nil {
		name = resolveVaultName(settings, v.root)
	}
	return VaultInfo{Root: v.root, Name: name, LinkedSystemFolders: v.linkedSystemFolders()}
}

// linkedSystemFolders lists the system folders with a symbolic link on the way
// to them. Anything but a real directory or nothing at all counts, so a stat
// that fails reports the folder rather than hiding it.
func (v *Vault) linkedSystemFolders() []string {
	linked := []string{}
	for _, folder := range AllFolders {
		root, err := v.folderRoot(folder)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(v.root, root)
		if err != nil || rel == "." {
			continue
		}
		walk := v.root
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			walk = filepath.Join(walk, part)
			info, err := os.Lstat(walk)
			if errors.Is(err, os.ErrNotExist) {
				break
			}
			if err != nil || !info.IsDir() {
				linked = append(linked, filepath.ToSlash(rel))
				break
			}
		}
	}
	return linked
}

func cloneSettings(settings VaultSettings) VaultSettings {
	folderIcons := make(map[string]FolderIconID, len(settings.FolderIcons))
	for key, value := range settings.FolderIcons {
		folderIcons[key] = value
	}
	folderColors := make(map[string]FolderColorID, len(settings.FolderColors))
	for key, value := range settings.FolderColors {
		folderColors[key] = value
	}
	favorites := make([]string, len(settings.Favorites))
	copy(favorites, settings.Favorites)
	// Nil stays nil: an absent map marshals away thanks to `omitempty`, and an
	// empty one would claim the vault has overrides it does not have.
	var systemFolderPaths map[string]string
	if settings.SystemFolderPaths != nil {
		systemFolderPaths = make(map[string]string, len(settings.SystemFolderPaths))
		for key, value := range settings.SystemFolderPaths {
			systemFolderPaths[key] = value
		}
	}
	// Nil stays nil here too (#458); the walker treats an absent Tasks object
	// as "nothing excluded".
	var tasks *TasksSettings
	if settings.Tasks != nil {
		excluded := make([]string, len(settings.Tasks.ExcludedFolders))
		copy(excluded, settings.Tasks.ExcludedFolders)
		var included []string
		if len(settings.Tasks.IncludedFolders) > 0 {
			included = make([]string, len(settings.Tasks.IncludedFolders))
			copy(included, settings.Tasks.IncludedFolders)
		}
		tasks = &TasksSettings{ExcludedFolders: excluded, IncludedFolders: included}
	}
	// The same rule for the two later pointer fields: a caller reading the
	// value SetSettings hands back must see what was written, not nil.
	var typstPreambles *TypstPreambleSettings
	if settings.TypstPreambles != nil {
		typstPreambles = &TypstPreambleSettings{Folder: settings.TypstPreambles.Folder}
	}
	var templates *TemplateFolderSettings
	if settings.Templates != nil {
		templates = &TemplateFolderSettings{Folder: settings.Templates.Folder}
	}
	var oneLine *OneLineSettings
	if settings.OneLine != nil {
		oneLine = &OneLineSettings{Folder: settings.OneLine.Folder}
	}
	var harper *HarperSettings
	if settings.Harper != nil {
		words := make([]string, len(settings.Harper.Words))
		copy(words, settings.Harper.Words)
		ignored := make([]string, len(settings.Harper.IgnoredLints))
		copy(ignored, settings.Harper.IgnoredLints)
		harper = &HarperSettings{Words: words, IgnoredLints: ignored}
	}
	dailyLegacyPatterns := make([]DateNotePatternSettings, len(settings.DailyNotes.LegacyPatterns))
	copy(dailyLegacyPatterns, settings.DailyNotes.LegacyPatterns)
	weeklyLegacyPatterns := make([]DateNotePatternSettings, len(settings.WeeklyNotes.LegacyPatterns))
	copy(weeklyLegacyPatterns, settings.WeeklyNotes.LegacyPatterns)
	monthlyLegacyPatterns := make([]DateNotePatternSettings, len(settings.MonthlyNotes.LegacyPatterns))
	copy(monthlyLegacyPatterns, settings.MonthlyNotes.LegacyPatterns)
	return VaultSettings{
		DisplayName:          settings.DisplayName,
		PrimaryNotesLocation: settings.PrimaryNotesLocation,
		DailyNotes: DailyNotesSettings{
			Enabled:                 settings.DailyNotes.Enabled,
			Directory:               settings.DailyNotes.Directory,
			TitlePattern:            settings.DailyNotes.TitlePattern,
			Locale:                  settings.DailyNotes.Locale,
			LegacyPatterns:          dailyLegacyPatterns,
			TemplateID:              settings.DailyNotes.TemplateID,
			TasksDueOnNoteDate:      settings.DailyNotes.TasksDueOnNoteDate,
			RolloverUnfinishedTasks: settings.DailyNotes.RolloverUnfinishedTasks,
		},
		WeeklyNotes: WeeklyNotesSettings{
			Enabled:        settings.WeeklyNotes.Enabled,
			Directory:      settings.WeeklyNotes.Directory,
			TitlePattern:   settings.WeeklyNotes.TitlePattern,
			Locale:         settings.WeeklyNotes.Locale,
			LegacyPatterns: weeklyLegacyPatterns,
			TemplateID:     settings.WeeklyNotes.TemplateID,
		},
		MonthlyNotes: MonthlyNotesSettings{
			Enabled:        settings.MonthlyNotes.Enabled,
			Directory:      settings.MonthlyNotes.Directory,
			TitlePattern:   settings.MonthlyNotes.TitlePattern,
			Locale:         settings.MonthlyNotes.Locale,
			LegacyPatterns: monthlyLegacyPatterns,
			TemplateID:     settings.MonthlyNotes.TemplateID,
		},
		DrawingsLocation:  settings.DrawingsLocation,
		DatabasesLocation: settings.DatabasesLocation,
		TasksLocation:     settings.TasksLocation,
		SharesLocation:    settings.SharesLocation,
		FolderIcons:       folderIcons,
		FolderColors:      folderColors,
		Favorites:         favorites,
		SystemFolderPaths: systemFolderPaths,
		Tasks:             tasks,
		TypstPreambles:    typstPreambles,
		Templates:         templates,
		OneLine:           oneLine,
		Harper:            harper,
	}
}

func normalizeDailyNotesDirectory(value string) string {
	trimmed := strings.Trim(value, "/")
	if trimmed == "" {
		return DefaultDailyNotesDirectory
	}
	return trimmed
}

func normalizeDailyNoteTitlePattern(value string) string {
	trimmed := strings.TrimSpace(strings.NewReplacer("/", "-", "\\", "-").Replace(value))
	if trimmed == "" {
		return DefaultDailyNoteTitlePattern
	}
	return trimmed
}

func normalizeDailyNoteLocale(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return DefaultDailyNoteLocale
	}
	return trimmed
}

func normalizeWeeklyNotesDirectory(value string) string {
	trimmed := strings.Trim(value, "/")
	if trimmed == "" {
		return DefaultWeeklyNotesDirectory
	}
	return trimmed
}

func normalizeWeeklyNoteTitlePattern(value string) string {
	trimmed := strings.TrimSpace(strings.NewReplacer("/", "-", "\\", "-").Replace(value))
	if trimmed == "" {
		return DefaultWeeklyNoteTitlePattern
	}
	return trimmed
}

func normalizeWeeklyNoteLocale(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return DefaultWeeklyNoteLocale
	}
	return trimmed
}

func normalizeMonthlyNotesDirectory(value string) string {
	trimmed := strings.Trim(value, "/")
	if trimmed == "" {
		return DefaultMonthlyNotesDirectory
	}
	return trimmed
}

func normalizeMonthlyNoteTitlePattern(value string) string {
	trimmed := strings.TrimSpace(strings.NewReplacer("/", "-", "\\", "-").Replace(value))
	if trimmed == "" {
		return DefaultMonthlyNoteTitlePattern
	}
	return trimmed
}

func normalizeMonthlyNoteLocale(value string) string {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return DefaultMonthlyNoteLocale
	}
	return trimmed
}

func normalizeDailyNoteLegacyPatterns(value []DateNotePatternSettings) []DateNotePatternSettings {
	out := []DateNotePatternSettings{}
	seen := map[string]bool{}
	for _, pattern := range value {
		next := DateNotePatternSettings{
			Directory:    normalizeDailyNotesDirectory(pattern.Directory),
			TitlePattern: normalizeDailyNoteTitlePattern(pattern.TitlePattern),
			Locale:       normalizeDailyNoteLocale(pattern.Locale),
		}
		key := next.Directory + "\x00" + next.TitlePattern + "\x00" + next.Locale
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, next)
	}
	return out
}

func normalizeWeeklyNoteLegacyPatterns(value []DateNotePatternSettings) []DateNotePatternSettings {
	out := []DateNotePatternSettings{}
	seen := map[string]bool{}
	for _, pattern := range value {
		next := DateNotePatternSettings{
			Directory:    normalizeWeeklyNotesDirectory(pattern.Directory),
			TitlePattern: normalizeWeeklyNoteTitlePattern(pattern.TitlePattern),
			Locale:       normalizeWeeklyNoteLocale(pattern.Locale),
		}
		key := next.Directory + "\x00" + next.TitlePattern + "\x00" + next.Locale
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, next)
	}
	return out
}

func normalizeMonthlyNoteLegacyPatterns(value []DateNotePatternSettings) []DateNotePatternSettings {
	out := []DateNotePatternSettings{}
	seen := map[string]bool{}
	for _, pattern := range value {
		next := DateNotePatternSettings{
			Directory:    normalizeMonthlyNotesDirectory(pattern.Directory),
			TitlePattern: normalizeMonthlyNoteTitlePattern(pattern.TitlePattern),
			Locale:       normalizeMonthlyNoteLocale(pattern.Locale),
		}
		key := next.Directory + "\x00" + next.TitlePattern + "\x00" + next.Locale
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, next)
	}
	return out
}

func normalizePrimaryNotesLocation(value PrimaryNotesLocation) PrimaryNotesLocation {
	if value == PrimaryNotesRoot {
		return PrimaryNotesRoot
	}
	return PrimaryNotesInbox
}

func normalizeVaultSettings(value VaultSettings, fallbackPrimary PrimaryNotesLocation) VaultSettings {
	folderIcons := map[string]FolderIconID{}
	for key, value := range value.FolderIcons {
		if key == "" {
			continue
		}
		if _, ok := validFolderIconIDs[value]; !ok {
			continue
		}
		folderIcons[key] = value
	}
	folderColors := map[string]FolderColorID{}
	for key, value := range value.FolderColors {
		if key == "" {
			continue
		}
		if _, ok := validFolderColorIDs[value]; !ok {
			continue
		}
		folderColors[key] = value
	}
	return VaultSettings{
		DisplayName: normalizeVaultDisplayName(value.DisplayName),
		PrimaryNotesLocation: normalizePrimaryNotesLocation(func() PrimaryNotesLocation {
			if value.PrimaryNotesLocation == "" {
				return fallbackPrimary
			}
			return value.PrimaryNotesLocation
		}()),
		DailyNotes: DailyNotesSettings{
			Enabled:                 value.DailyNotes.Enabled,
			Directory:               normalizeDailyNotesDirectory(value.DailyNotes.Directory),
			TitlePattern:            normalizeDailyNoteTitlePattern(value.DailyNotes.TitlePattern),
			Locale:                  normalizeDailyNoteLocale(value.DailyNotes.Locale),
			LegacyPatterns:          normalizeDailyNoteLegacyPatterns(value.DailyNotes.LegacyPatterns),
			TemplateID:              value.DailyNotes.TemplateID,
			TasksDueOnNoteDate:      value.DailyNotes.TasksDueOnNoteDate,
			RolloverUnfinishedTasks: value.DailyNotes.RolloverUnfinishedTasks,
		},
		WeeklyNotes: WeeklyNotesSettings{
			Enabled:        value.WeeklyNotes.Enabled,
			Directory:      normalizeWeeklyNotesDirectory(value.WeeklyNotes.Directory),
			TitlePattern:   normalizeWeeklyNoteTitlePattern(value.WeeklyNotes.TitlePattern),
			Locale:         normalizeWeeklyNoteLocale(value.WeeklyNotes.Locale),
			LegacyPatterns: normalizeWeeklyNoteLegacyPatterns(value.WeeklyNotes.LegacyPatterns),
			TemplateID:     value.WeeklyNotes.TemplateID,
		},
		MonthlyNotes: MonthlyNotesSettings{
			Enabled:        value.MonthlyNotes.Enabled,
			Directory:      normalizeMonthlyNotesDirectory(value.MonthlyNotes.Directory),
			TitlePattern:   normalizeMonthlyNoteTitlePattern(value.MonthlyNotes.TitlePattern),
			Locale:         normalizeMonthlyNoteLocale(value.MonthlyNotes.Locale),
			LegacyPatterns: normalizeMonthlyNoteLegacyPatterns(value.MonthlyNotes.LegacyPatterns),
			TemplateID:     value.MonthlyNotes.TemplateID,
		},
		DrawingsLocation:  normalizeFileLocation(value.DrawingsLocation),
		DatabasesLocation: normalizeFileLocation(value.DatabasesLocation),
		TasksLocation:     normalizeFileLocation(value.TasksLocation),
		SharesLocation:    normalizeShareLocation(value.SharesLocation),
		FolderIcons:       folderIcons,
		FolderColors:      folderColors,
		Favorites:         normalizeFavorites(value.Favorites),
		SystemFolderPaths: normalizeSystemFolderPaths(value.SystemFolderPaths),
		Tasks:             normalizeTasksSettings(value.Tasks),
		TypstPreambles:    normalizeTypstPreambleSettings(value.TypstPreambles),
		Templates:         normalizeTemplateFolderSettings(value.Templates),
		OneLine:           normalizeOneLineSettings(value.OneLine),
		Harper:            normalizeHarperSettings(value.Harper),
	}
}

// normalizeHarperSettings mirrors shared-domain's normalizeHarperVaultState:
// trimmed, de-duplicated words; ignored lints kept only when they are digit
// strings; nil when nothing is left so vault.json carries no empty block.
func normalizeHarperSettings(value *HarperSettings) *HarperSettings {
	if value == nil {
		return nil
	}
	words := uniqueTrimmedStrings(value.Words, func(string) bool { return true })
	ignored := uniqueTrimmedStrings(value.IgnoredLints, isDigitString)
	if len(words) == 0 && len(ignored) == 0 {
		return nil
	}
	return &HarperSettings{Words: words, IgnoredLints: ignored}
}

func uniqueTrimmedStrings(values []string, keep func(string) bool) []string {
	seen := map[string]struct{}{}
	result := []string{}
	for _, entry := range values {
		cleaned := strings.TrimSpace(entry)
		if cleaned == "" || !keep(cleaned) {
			continue
		}
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		result = append(result, cleaned)
	}
	return result
}

func isDigitString(value string) bool {
	for _, r := range value {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// normalizeFileLocation mirrors app-core's normalizeFileLocation: validate the
// mode (unknown → primary) and, for folder mode, trim whitespace and slashes so
// the stored value round-trips cleanly (#446).
func normalizeFileLocation(value FileLocationSetting) FileLocationSetting {
	switch value.Mode {
	case FileLocationActiveNote:
		return FileLocationSetting{Mode: FileLocationActiveNote}
	case FileLocationFolder:
		folder := strings.Trim(strings.TrimSpace(value.Folder), "/")
		return FileLocationSetting{Mode: FileLocationFolder, Folder: folder}
	default:
		return FileLocationSetting{Mode: FileLocationPrimary}
	}
}

func normalizeFavorites(value []string) []string {
	out := []string{}
	seen := map[string]struct{}{}
	for _, entry := range value {
		if entry == "" {
			continue
		}
		if _, ok := seen[entry]; ok {
			continue
		}
		seen[entry] = struct{}{}
		out = append(out, entry)
	}
	return out
}

func folderIconKey(folder NoteFolder, subpath string) string {
	return fmt.Sprintf("%s:%s", folder, subpath)
}

func rewriteFolderIconsForRename(
	folderIcons map[string]FolderIconID,
	folder NoteFolder,
	oldSubpath string,
	newSubpath string,
) map[string]FolderIconID {
	next := map[string]FolderIconID{}
	exactKey := folderIconKey(folder, oldSubpath)
	prefix := exactKey + "/"
	for key, value := range folderIcons {
		switch {
		case key == exactKey:
			next[folderIconKey(folder, newSubpath)] = value
		case strings.HasPrefix(key, prefix):
			next[folderIconKey(folder, newSubpath)+key[len(exactKey):]] = value
		default:
			next[key] = value
		}
	}
	return next
}

// rewriteFolderColorsForRename keeps a folder's accent color attached to it (and
// its descendants) when the folder is renamed, mirroring the icon rewrite. (#379)
func rewriteFolderColorsForRename(
	folderColors map[string]FolderColorID,
	folder NoteFolder,
	oldSubpath string,
	newSubpath string,
) map[string]FolderColorID {
	next := map[string]FolderColorID{}
	exactKey := folderIconKey(folder, oldSubpath)
	prefix := exactKey + "/"
	for key, value := range folderColors {
		switch {
		case key == exactKey:
			next[folderIconKey(folder, newSubpath)] = value
		case strings.HasPrefix(key, prefix):
			next[folderIconKey(folder, newSubpath)+key[len(exactKey):]] = value
		default:
			next[key] = value
		}
	}
	return next
}

func removeFolderIcons(
	folderIcons map[string]FolderIconID,
	folder NoteFolder,
	subpath string,
) map[string]FolderIconID {
	next := map[string]FolderIconID{}
	exactKey := folderIconKey(folder, subpath)
	prefix := exactKey + "/"
	for key, value := range folderIcons {
		if key == exactKey || strings.HasPrefix(key, prefix) {
			continue
		}
		next[key] = value
	}
	return next
}

// removeFolderColors drops the deleted folder's (and its descendants') accent
// colors, mirroring removeFolderIcons. (#379)
func removeFolderColors(
	folderColors map[string]FolderColorID,
	folder NoteFolder,
	subpath string,
) map[string]FolderColorID {
	next := map[string]FolderColorID{}
	exactKey := folderIconKey(folder, subpath)
	prefix := exactKey + "/"
	for key, value := range folderColors {
		if key == exactKey || strings.HasPrefix(key, prefix) {
			continue
		}
		next[key] = value
	}
	return next
}

func duplicateFolderIcons(
	folderIcons map[string]FolderIconID,
	folder NoteFolder,
	sourceSubpath string,
	targetSubpath string,
) map[string]FolderIconID {
	next := map[string]FolderIconID{}
	for key, value := range folderIcons {
		next[key] = value
	}
	exactKey := folderIconKey(folder, sourceSubpath)
	prefix := exactKey + "/"
	for key, value := range folderIcons {
		switch {
		case key == exactKey:
			next[folderIconKey(folder, targetSubpath)] = value
		case strings.HasPrefix(key, prefix):
			next[folderIconKey(folder, targetSubpath)+key[len(exactKey):]] = value
		}
	}
	return next
}

// duplicateFolderColors copies the source folder's (and descendants') accent
// colors onto the duplicated folder, mirroring duplicateFolderIcons. (#379)
func duplicateFolderColors(
	folderColors map[string]FolderColorID,
	folder NoteFolder,
	sourceSubpath string,
	targetSubpath string,
) map[string]FolderColorID {
	next := map[string]FolderColorID{}
	for key, value := range folderColors {
		next[key] = value
	}
	exactKey := folderIconKey(folder, sourceSubpath)
	prefix := exactKey + "/"
	for key, value := range folderColors {
		switch {
		case key == exactKey:
			next[folderIconKey(folder, targetSubpath)] = value
		case strings.HasPrefix(key, prefix):
			next[folderIconKey(folder, targetSubpath)+key[len(exactKey):]] = value
		}
	}
	return next
}

func (v *Vault) settingsPath() string {
	return filepath.Join(v.root, internalVaultDir, vaultSettingsFile)
}

func (v *Vault) commentsRoot() string {
	return filepath.Join(v.root, internalVaultDir, noteCommentsDir)
}

func (v *Vault) commentsPath(rel string) (string, error) {
	return SafeJoin(v.commentsRoot(), filepath.ToSlash(rel)+noteCommentsSuffix)
}

func (v *Vault) inferPrimaryNotesLocation() PrimaryNotesLocation {
	entries, err := os.ReadDir(v.root)
	if err != nil {
		return PrimaryNotesInbox
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") {
			continue
		}
		if _, reserved := reservedRootNames[name]; reserved {
			continue
		}
		if entry.IsDir() || strings.EqualFold(filepath.Ext(name), ".md") || isExcalidrawName(name) {
			return PrimaryNotesRoot
		}
	}
	return PrimaryNotesInbox
}

func (v *Vault) vaultLooksEmpty() bool {
	entries, err := os.ReadDir(v.root)
	if err != nil {
		return true
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".") || name == internalVaultDir {
			continue
		}
		return false
	}
	return true
}

// GetSettings reads the vault settings, reparsing vault.json only when the file
// on disk has actually changed. Every folderRoot() call consults the settings,
// so a single client refresh asked for them about five times and each ask meant
// a ReadDir of the root plus a read and a JSON parse of vault.json.
//
// The cache is keyed on the file's mtime and size, and one open handle serves
// both the stat and the read so the key always describes the bytes that were
// parsed. A stat of the path followed by a read of the path would leave a
// window where the file is swapped in between (js/file-system-race). This
// mirrors getVaultSettings in apps/desktop/src/main/vault.ts.
func (v *Vault) GetSettings() (VaultSettings, error) {
	file, err := os.Open(v.settingsPath())
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			v.invalidateSettingsCache()
			return normalizeVaultSettings(VaultSettings{}, v.inferPrimaryNotesLocation()), nil
		}
		return VaultSettings{}, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return VaultSettings{}, err
	}
	if cached, ok := v.cachedSettings(info); ok {
		return cached, nil
	}
	raw, err := io.ReadAll(file)
	if err != nil {
		return VaultSettings{}, err
	}
	var settings VaultSettings
	if err := json.Unmarshal(raw, &settings); err != nil {
		return VaultSettings{}, err
	}
	normalized := normalizeVaultSettings(settings, v.inferPrimaryNotesLocation())
	v.storeSettingsCache(normalized, info)
	return cloneSettings(normalized), nil
}

// cachedSettings returns the cached settings when they were parsed from a
// vault.json with this exact mtime and size. The copy is defensive: callers
// mutate what GetSettings hands them.
func (v *Vault) cachedSettings(info os.FileInfo) (VaultSettings, bool) {
	v.settingsMu.Lock()
	defer v.settingsMu.Unlock()
	cached := v.settingsCache
	if cached == nil || cached.size != info.Size() || !cached.modTime.Equal(info.ModTime()) {
		return VaultSettings{}, false
	}
	return cloneSettings(cached.settings), true
}

func (v *Vault) storeSettingsCache(settings VaultSettings, info os.FileInfo) {
	v.settingsMu.Lock()
	defer v.settingsMu.Unlock()
	v.settingsCache = &cachedVaultSettings{
		settings: cloneSettings(settings),
		modTime:  info.ModTime(),
		size:     info.Size(),
	}
}

func (v *Vault) invalidateSettingsCache() {
	v.settingsMu.Lock()
	defer v.settingsMu.Unlock()
	v.settingsCache = nil
}

// SetSettings writes vault.json under the vault lock, so the sync store records
// it like any other write.
func (v *Vault) SetSettings(next VaultSettings) (VaultSettings, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.setSettingsLocked(next)
}

// SetSettingsKeepingOneLine is SetSettings for a client that does not know the
// `oneLine` key: leaving it out says nothing about the journal's name.
func (v *Vault) SetSettingsKeepingOneLine(next VaultSettings) (VaultSettings, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	// A vault.json that cannot be read has no name to keep, and is replaced.
	if stored, err := v.GetSettings(); err == nil {
		next.OneLine = stored.OneLine
	}
	return v.setSettingsLocked(next)
}

// setSettingsLocked is SetSettings for a caller that already holds v.mu.
func (v *Vault) setSettingsLocked(next VaultSettings) (VaultSettings, error) {
	fallbackPrimary := v.inferPrimaryNotesLocation()
	normalized := normalizeVaultSettings(next, fallbackPrimary)
	// Read before the write, while the cache still answers with the old value:
	// a note's tags depend on the preamble folder (#562), so cached metas
	// describe the previous setting the moment it moves.
	previousPreambleFolder := v.typstPreambleFolder()
	if err := os.MkdirAll(filepath.Dir(v.settingsPath()), v.dirMode); err != nil {
		return VaultSettings{}, err
	}
	data, err := json.MarshalIndent(normalized, "", "  ")
	if err != nil {
		return VaultSettings{}, err
	}
	if err := os.WriteFile(v.settingsPath(), data, v.fileMode); err != nil {
		return VaultSettings{}, err
	}
	// The next read re-parses rather than trusting a same-tick mtime.
	v.invalidateSettingsCache()
	v.syncTouched(v.settingsPath())
	v.invalidateTextSearchCache()
	if resolveTypstPreambleFolder(normalized) != previousPreambleFolder {
		v.invalidateNoteMetaCache()
	}
	return cloneSettings(normalized), nil
}

func (v *Vault) primaryNotesRoot() (string, error) {
	settings, err := v.GetSettings()
	if err != nil {
		return "", err
	}
	if settings.PrimaryNotesLocation == PrimaryNotesRoot {
		return v.root, nil
	}
	// Resolve through the override, the same as EnsureLayout: hardcoding
	// `inbox` here made every inbox read and write miss a remapped inbox while
	// the layout pass dutifully created the remapped directory. (#115)
	return filepath.Join(v.root, resolveFolderPath(FolderInbox, settings.SystemFolderPaths)), nil
}

func (v *Vault) folderRoot(folder NoteFolder) (string, error) {
	if folder == FolderInbox {
		return v.primaryNotesRoot()
	}
	settings, err := v.GetSettings()
	if err != nil {
		return "", err
	}
	p := resolveFolderPath(folder, settings.SystemFolderPaths)
	return filepath.Join(v.root, p), nil
}

// openedBefore reports whether this folder has been a vault already:
// `.zennotes` holds more than a vault.json someone put there by hand.
func (v *Vault) openedBefore() bool {
	entries, err := os.ReadDir(filepath.Join(v.root, internalVaultDir))
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".") && name != vaultSettingsFile {
			return true
		}
	}
	return false
}

// EnsureLayout seeds a welcome note in a brand new vault, a folder with nothing
// in it. A git repository with no files yet is somebody's project, and a vault
// whose notes were all deleted does not want the note back. It creates no system
// folder: the first note that goes into one makes it, and a missing folder lists
// as empty. Matches src/main/vault.ts ensureVaultLayout. (zennotes#1204)
func (v *Vault) EnsureLayout() error {
	if !v.vaultLooksEmpty() || v.openedBefore() {
		return nil
	}
	if _, err := os.Lstat(filepath.Join(v.root, ".git")); err == nil {
		return nil
	}
	welcomeDir, err := v.primaryNotesRoot()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(welcomeDir, v.dirMode); err != nil {
		return err
	}
	_ = os.WriteFile(filepath.Join(welcomeDir, "Welcome.md"), []byte(welcomeNote), v.fileMode)
	return nil
}

// --- Listing ---

func validCachedNoteMeta(meta NoteMeta, path string) bool {
	if meta.Path != path || meta.Title == "" || !IsValidFolder(meta.Folder) {
		return false
	}
	if meta.Tags == nil || meta.Wikilinks == nil || meta.AssetEmbeds == nil || meta.Aliases == nil || meta.MarkdownHrefs == nil {
		return false
	}
	return true
}

func (v *Vault) hydratePersistedNoteMetaCache() {
	v.metaCacheMu.Lock()
	if v.metaCacheLoad {
		v.metaCacheMu.Unlock()
		return
	}
	v.metaCacheLoad = true
	v.metaCacheMu.Unlock()

	raw, err := os.ReadFile(v.noteMetaCachePath())
	if err != nil {
		return
	}
	var persisted persistedNoteMetaCache
	if err := json.Unmarshal(raw, &persisted); err != nil || persisted.Version != noteMetaCacheVersion {
		return
	}

	entries := map[string]noteMetaCacheEntry{}
	for _, entry := range persisted.Entries {
		if entry.Path == "" || !validCachedNoteMeta(entry.Meta, entry.Path) {
			continue
		}
		abs, err := SafeJoin(v.root, entry.Path)
		if err != nil {
			continue
		}
		entries[abs] = noteMetaCacheEntry{
			mtimeMs: entry.MtimeMs,
			size:    entry.Size,
			meta:    entry.Meta,
		}
	}
	if len(entries) == 0 {
		return
	}

	v.metaCacheMu.Lock()
	for key, entry := range entries {
		v.metaCache[key] = entry
	}
	v.metaCacheMu.Unlock()
}

func (v *Vault) persistNoteMetaCacheSnapshot(metas []NoteMeta) {
	if os.Getenv("ZEN_PERF_DISABLE_PERSISTED_META_CACHE") == "1" {
		return
	}
	v.metaCacheMu.Lock()
	generation := v.metaCacheGen
	v.metaCacheMu.Unlock()
	if len(metas) == 0 {
		return
	}
	metas = append([]NoteMeta(nil), metas...)

	v.pending.Add(1)
	go func(metas []NoteMeta, generation uint64) {
		defer v.pending.Done()
		time.Sleep(time.Second)

		entries := make([]persistedNoteMetaEntry, 0, len(metas))
		v.metaCacheMu.Lock()
		if v.metaCacheGen != generation {
			v.metaCacheMu.Unlock()
			return
		}
		for _, meta := range metas {
			abs, err := SafeJoin(v.root, meta.Path)
			if err != nil {
				continue
			}
			cached, ok := v.metaCache[abs]
			if !ok {
				continue
			}
			metaCopy := cached.meta
			metaCopy.SiblingOrder = meta.SiblingOrder
			entries = append(entries, persistedNoteMetaEntry{
				Path:    meta.Path,
				MtimeMs: cached.mtimeMs,
				Size:    cached.size,
				Meta:    metaCopy,
			})
		}
		v.metaCacheMu.Unlock()
		if len(entries) == 0 {
			return
		}

		target := v.noteMetaCachePath()
		temp := fmt.Sprintf("%s.%d.%d.tmp", target, os.Getpid(), time.Now().UnixNano())
		if err := os.MkdirAll(filepath.Dir(target), v.dirMode); err != nil {
			return
		}
		data, err := json.Marshal(persistedNoteMetaCache{
			Version: noteMetaCacheVersion,
			Entries: entries,
		})
		if err != nil {
			return
		}
		data = append(data, '\n')
		if err := os.WriteFile(temp, data, v.fileMode); err != nil {
			return
		}
		v.metaCacheMu.Lock()
		stillCurrent := v.metaCacheGen == generation
		v.metaCacheMu.Unlock()
		if !stillCurrent {
			_ = os.Remove(temp)
			return
		}
		if err := os.Rename(temp, target); err != nil {
			_ = os.Remove(temp)
		}
	}(metas, generation)
}

// ListNotes walks every top-level folder and returns metadata for each
// note. Sibling order is the directory-listing order per folder, which
// matches the TS version's behaviour for non-sorted filesystems.
// isSkippableWalkErr reports whether a directory-walk error should skip the
// offending entry and keep scanning, rather than aborting the whole vault scan.
// Covers entries that vanished mid-scan and, importantly for self-hosted
// servers, entries the process lacks permission to read (e.g. a vault copied in
// with root-owned files while the container runs as a non-root user). (#159)
func isSkippableWalkErr(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission)
}

func (v *Vault) ListNotes() ([]NoteMeta, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	v.hydratePersistedNoteMetaCache()

	settings, err := v.GetSettings()
	if err != nil {
		return nil, err
	}
	hiddenRootNames := hiddenPrimaryRootNames(settings)

	type noteFile struct {
		folder  NoteFolder
		path    string
		symlink bool
	}

	files := []noteFile{}
	for _, folder := range AllFolders {
		folderRoot, err := v.folderRoot(folder)
		if err != nil {
			return nil, err
		}
		isPrimaryRoot := folder == FolderInbox && filepath.Clean(folderRoot) == filepath.Clean(v.root)
		err = filepath.WalkDir(folderRoot, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				if isSkippableWalkErr(err) {
					return nil
				}
				return err
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".") && path != folderRoot {
					return filepath.SkipDir
				}
				// A `<Name>.base` folder is NOT skipped here. Its record pages are
				// real notes: the user opens them, writes in them, and links to
				// them, and the desktop lists them exactly like any other note.
				// Skipping the folder made every wikilink into a database resolve
				// to nothing on a remote vault while working locally (#527). Only
				// `.md` files are collected below, so the database's own data.csv
				// and schema.json still never surface as notes. ListFolders and
				// ListAssets DO skip it, deliberately: the internals are not loose
				// folders or attachments, and the renderer draws the database
				// itself rather than its directory.
				if isPrimaryRoot && path != folderRoot {
					parent := filepath.Dir(path)
					if filepath.Clean(parent) == filepath.Clean(folderRoot) {
						if shouldHidePrimaryRootName(d.Name(), hiddenRootNames) {
							return filepath.SkipDir
						}
					}
				}
				return nil
			}
			if isPrimaryRoot {
				parent := filepath.Dir(path)
				if filepath.Clean(parent) == filepath.Clean(folderRoot) {
					if shouldHidePrimaryRootName(d.Name(), hiddenRootNames) {
						// Not SkipDir: on anything but a directory, which is what
						// WalkDir calls a link, that skips the rest of the parent,
						// and the parent here is the whole vault root.
						return nil
					}
				}
			}
			if !strings.EqualFold(filepath.Ext(d.Name()), ".md") && !isExcalidrawName(d.Name()) {
				return nil
			}
			files = append(files, noteFile{folder: folder, path: path, symlink: d.Type()&os.ModeSymlink != 0})
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	results := make([]NoteMeta, len(files))
	ok := make([]bool, len(files))
	limit := noteMetaReadLimit
	if len(files) < limit {
		limit = len(files)
	}
	sem := make(chan struct{}, limit)
	// Resolved once for the whole scan, not once per note: this loop reads a
	// meta per file across a pool of goroutines, and resolving inside would
	// open and stat vault.json (and take settingsMu) for every one of them.
	preambleFolder := v.typstPreambleFolder()
	var wg sync.WaitGroup
	for index, file := range files {
		wg.Add(1)
		go func(index int, file noteFile) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			meta, err := v.readMetaWithPreambleFolder(file.folder, file.path, preambleFolder)
			if err != nil {
				return // skip unreadable files silently
			}
			// Set here, not in the meta: the meta cache is keyed by path and
			// mtime, which a file swapped for a link can keep.
			meta.Symlink = file.symlink
			results[index] = meta
			ok[index] = true
		}(index, file)
	}
	wg.Wait()

	out := make([]NoteMeta, 0, len(files))
	for index, meta := range results {
		if ok[index] {
			out = append(out, meta)
		}
	}

	// sibling order per directory (by appearance in out for that dir)
	assignSiblingOrder(out, func(m NoteMeta) string {
		return filepath.Dir(m.Path)
	}, func(m *NoteMeta, i int) { m.SiblingOrder = i })
	v.persistNoteMetaCacheSnapshot(out)
	return out, nil
}

func assignSiblingOrder[T any](list []T, key func(T) string, set func(*T, int)) {
	counts := map[string]int{}
	for i := range list {
		k := key(list[i])
		set(&list[i], counts[k])
		counts[k]++
	}
}

// ListFolders enumerates every non-root subdirectory under each top-level folder.
func (v *Vault) ListFolders() ([]FolderEntry, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	settings, err := v.GetSettings()
	if err != nil {
		return nil, err
	}
	hiddenRootNames := hiddenPrimaryRootNames(settings)
	out := []FolderEntry{}
	for _, folder := range AllFolders {
		folderRoot, err := v.folderRoot(folder)
		if err != nil {
			return nil, err
		}
		isPrimaryRoot := folder == FolderInbox && filepath.Clean(folderRoot) == filepath.Clean(v.root)
		err = filepath.WalkDir(folderRoot, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				if isSkippableWalkErr(err) {
					return nil
				}
				return err
			}
			if !d.IsDir() {
				return nil
			}
			if path == folderRoot {
				return nil
			}
			if strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			if isPrimaryRoot {
				parent := filepath.Dir(path)
				if filepath.Clean(parent) == filepath.Clean(folderRoot) {
					if shouldHidePrimaryRootName(d.Name(), hiddenRootNames) {
						return filepath.SkipDir
					}
				}
			}
			rel, err := filepath.Rel(folderRoot, path)
			if err != nil {
				return nil
			}
			out = append(out, FolderEntry{
				Folder:  folder,
				Subpath: filepath.ToSlash(rel),
			})
			// A `<Name>.base` database folder is listed (the renderer shows it as
			// a database) but its internals are not exposed as folders.
			if isFormDirName(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Folder != out[j].Folder {
			return out[i].Folder < out[j].Folder
		}
		return out[i].Subpath < out[j].Subpath
	})
	assignSiblingOrder(out, func(f FolderEntry) string {
		parent := filepath.Dir(f.Subpath)
		return string(f.Folder) + "/" + parent
	}, func(f *FolderEntry, i int) { f.SiblingOrder = i })
	return out, nil
}

// ListAssets walks the attachments directory.
func (v *Vault) ListAssets() ([]AssetMeta, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	out := []AssetMeta{}
	var walk func(dir string) error
	walk = func(dir string) error {
		entries, err := os.ReadDir(dir)
		if err != nil {
			if isSkippableWalkErr(err) {
				return nil
			}
			return err
		}
		for index, entry := range entries {
			name := entry.Name()
			if strings.HasPrefix(name, ".") || IsAtomicWriteTempPath(name) {
				continue
			}
			full := filepath.Join(dir, name)
			if entry.IsDir() {
				if filepath.Clean(dir) == filepath.Clean(v.root) && name == internalVaultDir {
					continue
				}
				if isFormDirName(name) {
					continue // database folder — its data.csv/schema.json aren't assets
				}
				if err := walk(full); err != nil {
					if isSkippableWalkErr(err) {
						continue
					}
					return err
				}
				continue
			}
			isLink := entry.Type()&os.ModeSymlink != 0
			if (!entry.Type().IsRegular() && !isLink) || strings.EqualFold(filepath.Ext(name), ".md") || isExcalidrawName(name) {
				continue
			}
			info, err := entry.Info()
			if err != nil {
				continue
			}
			rel, err := filepath.Rel(v.root, full)
			if err != nil {
				continue
			}
			if isLink {
				// A link to a file inside the vault is an attachment like any
				// other: asset requests serve it through SafeJoin, and the web
				// app calls an embed missing from this list "not on this
				// device". A link that escapes the vault is refused there, so
				// it is left out here too, as is a broken one or one to a
				// folder.
				if _, err := SafeJoin(v.root, filepath.ToSlash(rel)); err != nil {
					continue
				}
				if info, err = os.Stat(full); err != nil || !info.Mode().IsRegular() {
					continue
				}
			}
			out = append(out, AssetMeta{
				Path:         filepath.ToSlash(rel),
				Name:         name,
				Kind:         kindForExt(strings.ToLower(filepath.Ext(name))),
				SiblingOrder: index,
				Size:         info.Size(),
				UpdatedAt:    info.ModTime().UnixMilli(),
				Symlink:      isLink,
			})
		}
		return nil
	}
	if err := walk(v.root); err != nil {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool {
		return out[i].UpdatedAt > out[j].UpdatedAt
	})
	return out, nil
}

func (v *Vault) HasAssetsDir() bool {
	v.mu.RLock()
	defer v.mu.RUnlock()
	for _, dir := range append([]string{AssetsDir}, legacyAttachmentsDirs...) {
		info, err := os.Stat(filepath.Join(v.root, dir))
		if err == nil && info.IsDir() {
			return true
		}
	}
	return false
}

func kindForExt(ext string) string {
	switch ext {
	case ".apng", ".avif", ".gif", ".jpeg", ".jpg", ".png", ".svg", ".webp":
		return "image"
	case ".pdf":
		return "pdf"
	case ".aac", ".flac", ".m4a", ".mp3", ".ogg", ".wav":
		return "audio"
	case ".m4v", ".mov", ".mp4", ".ogv", ".webm":
		return "video"
	}
	return "file"
}

// --- Read / Write ---

// buildNoteMeta assembles NoteMeta for a note-like file. Excalidraw drawings
// store JSON, not Markdown, so their tags/wikilinks/excerpt are skipped — a hex
// color like "#1971c2" in the scene must not register as a #tag.
func buildNoteMeta(relPosix, title string, folder NoteFolder, info os.FileInfo, bodyStr, preambleFolder string) NoteMeta {
	meta := NoteMeta{
		Path:          relPosix,
		Title:         title,
		Folder:        folder,
		CreatedAt:     info.ModTime().UnixMilli(),
		UpdatedAt:     info.ModTime().UnixMilli(),
		Size:          info.Size(),
		Tags:          []string{},
		Wikilinks:     []string{},
		Aliases:       []string{},
		MarkdownHrefs: []string{},
		AssetEmbeds:   []string{},
	}
	if isExcalidrawName(relPosix) {
		return meta
	}
	meta.Wikilinks = ExtractWikilinks(bodyStr)
	meta.Aliases = frontmatterAliases(bodyStr)
	meta.MarkdownHrefs = markdownLinkHrefs(bodyStr)
	meta.AssetEmbeds = ExtractAssetEmbeds(bodyStr)
	meta.HasAttachments = BodyHasLocalAsset(bodyStr)
	meta.Excerpt = BuildExcerpt(bodyStr)
	// A Typst preamble holds Typst source, not prose: `#let vec(x) = bold(x)`
	// and the `#var` references in its formulas are variables, so indexing them
	// filled the tag list with `let` and every variable name (#562). Tags only:
	// the note keeps its excerpt, wikilinks and searchability.
	if isTypstPreamblePath(relPosix, preambleFolder) {
		return meta
	}
	meta.Tags = ExtractTags(bodyStr)
	return meta
}

func (v *Vault) readMeta(folder NoteFolder, abs string) (NoteMeta, error) {
	return v.readMetaWithPreambleFolder(folder, abs, v.typstPreambleFolder())
}

// readMetaWithPreambleFolder is readMeta with the preamble folder already
// resolved, for callers reading many notes at once.
func (v *Vault) readMetaWithPreambleFolder(
	folder NoteFolder,
	abs, preambleFolder string,
) (NoteMeta, error) {
	info, err := os.Stat(abs)
	if err != nil {
		return NoteMeta{}, err
	}
	rel, err := filepath.Rel(v.root, abs)
	if err != nil {
		return NoteMeta{}, err
	}
	relPosix := filepath.ToSlash(rel)
	statMtimeMs := mtimeMs(info)
	v.metaCacheMu.Lock()
	cached, ok := v.metaCache[abs]
	if ok &&
		sameMtimeMs(cached.mtimeMs, statMtimeMs) &&
		cached.size == info.Size() &&
		cached.meta.Path == relPosix &&
		cached.meta.Folder == folder {
		meta := cached.meta
		v.metaCacheMu.Unlock()
		return meta, nil
	}
	v.metaCacheMu.Unlock()

	body, err := os.ReadFile(abs)
	if err != nil {
		return NoteMeta{}, err
	}
	bodyStr := string(body)

	title := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs))

	meta := buildNoteMeta(relPosix, title, folder, info, bodyStr, preambleFolder)
	v.metaCacheMu.Lock()
	v.metaCache[abs] = noteMetaCacheEntry{
		mtimeMs: statMtimeMs,
		size:    info.Size(),
		meta:    meta,
	}
	v.metaCacheMu.Unlock()
	return meta, nil
}

// NoteSize is how large a note is on disk, without reading it.
func (v *Vault) NoteSize(rel string) (int64, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	abs, err := SafeJoin(v.root, rel)
	if err != nil {
		return 0, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return 0, err
	}
	return info.Size(), nil
}

func (v *Vault) ReadNote(rel string) (NoteContent, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	abs, err := SafeJoin(v.root, rel)
	if err != nil {
		return NoteContent{}, err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return NoteContent{}, err
	}
	// The stat above already knows the answer, so say it here instead of
	// reading and then guessing from the platform's errno.
	if info.IsDir() {
		return NoteContent{}, ErrIsDirectory
	}
	body, err := os.ReadFile(abs)
	if err != nil {
		return NoteContent{}, err
	}
	folder, _ := v.folderOf(abs)
	bodyStr := string(body)
	rel = filepath.ToSlash(rel)
	title := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs))
	meta := buildNoteMeta(rel, title, folder, info, bodyStr, v.typstPreambleFolder())
	meta.Sha256 = contentSha256(body)
	return NoteContent{NoteMeta: meta, Body: bodyStr}, nil
}

// ErrNoteChanged refuses a conditional write: the note on disk is not the
// version the client read (someone else saved it, or deleted it, since).
var ErrNoteChanged = errors.New("note changed since it was read")

// contentSha256 names a note's bytes exactly as they are on disk. Clients
// never hash on their side; they echo what a read or a write returned, so the
// value never depends on how JSON carried the body (a stray non-UTF-8 byte
// reaches the client as U+FFFD, and a client-side hash of that would never
// match the file).
func contentSha256(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// IsSha256Hex reports whether s is a hex SHA-256, in either case.
func IsSha256Hex(s string) bool {
	if len(s) != sha256.Size*2 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func (v *Vault) WriteNote(rel, body string) (NoteMeta, error) {
	return v.WriteNoteIfUnchanged(rel, body, "")
}

// WriteNoteIfUnchanged writes the note only while its bytes on disk still
// hash to baseSha256, checked under the same lock as the write, so nothing
// can land between the check and the write. An empty baseSha256 writes
// unconditionally, which is what every client before conditional writes
// sends. A note that is gone counts as changed: it was there when the client
// read it, and recreating it is the client's decision, made by writing again
// without a base.
func (v *Vault) WriteNoteIfUnchanged(rel, body, baseSha256 string) (NoteMeta, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	abs, err := SafeJoin(v.root, rel)
	if err != nil {
		return NoteMeta{}, err
	}
	if baseSha256 != "" {
		current, err := os.ReadFile(abs)
		if errors.Is(err, os.ErrNotExist) {
			return NoteMeta{}, fmt.Errorf("%w: %s is no longer on the server", ErrNoteChanged, filepath.ToSlash(rel))
		}
		if err != nil {
			return NoteMeta{}, err
		}
		if !strings.EqualFold(contentSha256(current), baseSha256) {
			return NoteMeta{}, fmt.Errorf("%w: %s", ErrNoteChanged, filepath.ToSlash(rel))
		}
	}
	data := []byte(body)
	if err := writeFileAtomic(abs, data, v.fileMode, v.dirMode); err != nil {
		return NoteMeta{}, err
	}
	v.syncTouched(abs)
	v.invalidateTextSearchCache()
	folder, _ := v.folderOf(abs)
	meta, err := v.readMeta(folder, abs)
	if err != nil {
		return NoteMeta{}, err
	}
	meta.Sha256 = contentSha256(data)
	return meta, nil
}

func newCommentID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("comment-%d", time.Now().UnixNano())
}

func normalizeComment(input NoteComment, notePath string) (NoteComment, bool) {
	body := strings.TrimSpace(input.Body)
	if body == "" {
		return NoteComment{}, false
	}
	start := input.AnchorStart
	if start < 0 {
		start = 0
	}
	end := input.AnchorEnd
	if end < 0 {
		end = start
	}
	if end < start {
		start, end = end, start
	}
	anchorText := strings.Join(strings.Fields(input.AnchorText), " ")
	if len(anchorText) > 500 {
		anchorText = anchorText[:500]
	}
	now := time.Now().UnixMilli()
	createdAt := input.CreatedAt
	if createdAt <= 0 {
		createdAt = now
	}
	updatedAt := input.UpdatedAt
	if updatedAt <= 0 {
		updatedAt = now
	}
	id := strings.TrimSpace(input.ID)
	if id == "" {
		id = newCommentID()
	}
	return NoteComment{
		ID:          id,
		NotePath:    notePath,
		AnchorStart: start,
		AnchorEnd:   end,
		AnchorText:  anchorText,
		Body:        body,
		CreatedAt:   createdAt,
		UpdatedAt:   updatedAt,
		ResolvedAt:  input.ResolvedAt,
		Author:      normalizeCommentAuthor(input.Author),
		ParentID:    strings.TrimSpace(input.ParentID),
	}, true
}

// normalizeCommentAuthor collapses whitespace and caps the name, mirroring
// normalizeCommentAuthor in shared-domain/note-comments.ts.
func normalizeCommentAuthor(raw string) string {
	author := strings.Join(strings.Fields(raw), " ")
	if len(author) > 80 {
		author = author[:80]
	}
	return author
}

func normalizeComments(inputs []NoteComment, notePath string) []NoteComment {
	out := make([]NoteComment, 0, len(inputs))
	seen := map[string]struct{}{}
	for _, input := range inputs {
		comment, ok := normalizeComment(input, notePath)
		if !ok {
			continue
		}
		if _, exists := seen[comment.ID]; exists {
			continue
		}
		seen[comment.ID] = struct{}{}
		out = append(out, comment)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].CreatedAt == out[j].CreatedAt {
			return out[i].ID < out[j].ID
		}
		return out[i].CreatedAt < out[j].CreatedAt
	})
	// A reply whose parent is gone (or is itself) stays as a comment of its
	// own rather than vanishing from the thread view.
	ids := make(map[string]struct{}, len(out))
	for _, comment := range out {
		ids[comment.ID] = struct{}{}
	}
	for i := range out {
		if out[i].ParentID == "" {
			continue
		}
		if _, ok := ids[out[i].ParentID]; !ok || out[i].ParentID == out[i].ID {
			out[i].ParentID = ""
		}
	}
	return out
}

func (v *Vault) readNoteCommentsLocked(rel string) ([]NoteComment, error) {
	notePath := filepath.ToSlash(rel)
	abs, err := v.commentsPath(notePath)
	if err != nil {
		return nil, err
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []NoteComment{}, nil
		}
		return nil, err
	}
	var envelope struct {
		Comments []NoteComment `json:"comments"`
	}
	if err := json.Unmarshal(raw, &envelope); err == nil && envelope.Comments != nil {
		return normalizeComments(envelope.Comments, notePath), nil
	}
	var comments []NoteComment
	if err := json.Unmarshal(raw, &comments); err != nil {
		return []NoteComment{}, nil
	}
	return normalizeComments(comments, notePath), nil
}

func (v *Vault) ReadNoteComments(rel string) ([]NoteComment, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return v.readNoteCommentsLocked(rel)
}

func (v *Vault) writeNoteCommentsLocked(rel string, comments []NoteComment) ([]NoteComment, error) {
	notePath := filepath.ToSlash(rel)
	normalized := normalizeComments(comments, notePath)
	abs, err := v.commentsPath(notePath)
	if err != nil {
		return nil, err
	}
	if len(normalized) == 0 {
		if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		v.syncTouched(abs)
		return []NoteComment{}, nil
	}
	if err := os.MkdirAll(filepath.Dir(abs), v.dirMode); err != nil {
		return nil, err
	}
	data, err := json.MarshalIndent(struct {
		Version  int           `json:"version"`
		Comments []NoteComment `json:"comments"`
	}{Version: 1, Comments: normalized}, "", "  ")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(abs, data, v.fileMode); err != nil {
		return nil, err
	}
	v.syncTouched(abs)
	return normalized, nil
}

func (v *Vault) WriteNoteComments(rel string, comments []NoteComment) ([]NoteComment, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.writeNoteCommentsLocked(rel, comments)
}

func (v *Vault) removeNoteCommentsLocked(rel string) error {
	abs, err := v.commentsPath(rel)
	if err != nil {
		return err
	}
	if err := os.Remove(abs); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	v.syncTouched(abs)
	return nil
}

func (v *Vault) moveNoteCommentsLocked(oldRel, nextRel string) error {
	oldAbs, err := v.commentsPath(oldRel)
	if err != nil {
		return err
	}
	nextAbs, err := v.commentsPath(nextRel)
	if err != nil {
		return err
	}
	if oldAbs == nextAbs {
		return nil
	}
	if _, err := os.Stat(oldAbs); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if err := os.MkdirAll(filepath.Dir(nextAbs), v.dirMode); err != nil {
		return err
	}
	if _, err := os.Stat(nextAbs); err == nil {
		existing, err := v.readNoteCommentsLocked(nextRel)
		if err != nil {
			return err
		}
		moving, err := v.readNoteCommentsLocked(oldRel)
		if err != nil {
			return err
		}
		if _, err := v.writeNoteCommentsLocked(nextRel, append(existing, moving...)); err != nil {
			return err
		}
		if err := os.Remove(oldAbs); err != nil {
			return err
		}
		v.syncTouched(oldAbs)
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(oldAbs, nextAbs); err != nil {
		return err
	}
	v.syncMoved(oldAbs, nextAbs)
	return nil
}

func (v *Vault) copyNoteCommentsLocked(sourceRel, nextRel string) error {
	source, err := v.readNoteCommentsLocked(sourceRel)
	if err != nil {
		return err
	}
	if len(source) == 0 {
		return nil
	}
	now := time.Now().UnixMilli()
	copyComments := make([]NoteComment, 0, len(source))
	for _, comment := range source {
		comment.ID = newCommentID()
		comment.NotePath = filepath.ToSlash(nextRel)
		comment.CreatedAt = now
		comment.UpdatedAt = now
		copyComments = append(copyComments, comment)
	}
	_, err = v.writeNoteCommentsLocked(nextRel, copyComments)
	return err
}

// folderOf classifies an absolute path by the folder it lives in, honoring the
// on-disk overrides: without them a note in a remapped trash directory came
// back tagged `inbox`, and a restore lost the subfolder it was trashed from.
// typstPreambleFolder resolves the vault's preamble folder (#562) the same way
// folderOf resolves the system-folder remap: through GetSettings, whose parse
// is cached against vault.json's identity. Falls back to the default when the
// settings cannot be read, so a note is never mistaken for a preamble.
func (v *Vault) typstPreambleFolder() string {
	settings, err := v.GetSettings()
	if err != nil {
		return DefaultTypstPreambleFolder
	}
	return resolveTypstPreambleFolder(settings)
}

func (v *Vault) folderOf(abs string) (NoteFolder, bool) {
	rel, err := filepath.Rel(v.root, abs)
	if err != nil {
		return "", false
	}
	var paths map[string]string
	if settings, err := v.GetSettings(); err == nil {
		paths = settings.SystemFolderPaths
	}
	return FolderForRelativePathWithSettings(rel, paths)
}

// --- Create / Rename / Delete ---

func (v *Vault) CreateNote(folder NoteFolder, title, subpath string) (NoteMeta, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !IsValidFolder(folder) {
		return NoteMeta{}, fmt.Errorf("invalid folder: %s", folder)
	}
	if title == "" {
		title = defaultTitle()
	}
	title = sanitizeFileStem(title)
	dir, err := v.folderRoot(folder)
	if err != nil {
		return NoteMeta{}, err
	}
	if subpath != "" {
		sub, err := SafeDestination(dir, subpath)
		if err != nil {
			return NoteMeta{}, err
		}
		if folder == FolderInbox {
			if err := v.refuseOwnFolder(dir, sub); err != nil {
				return NoteMeta{}, err
			}
		}
		dir = sub
	}
	if err := os.MkdirAll(dir, v.dirMode); err != nil {
		return NoteMeta{}, err
	}
	abs, err := uniquePath(dir, title, ".md")
	if err != nil {
		return NoteMeta{}, err
	}
	// Seed the same `# Title` body the desktop app writes (main vault.ts and
	// the MCP vault-ops both do), from the FINAL on-disk stem so a deduped
	// "Title 2" heads itself correctly. A remote vault otherwise creates
	// blank notes where a local one has its title, which is most visible on
	// daily notes, whose date heading is the whole point.
	stem := strings.TrimSuffix(filepath.Base(abs), ".md")
	if err := writeNewFile(abs, fmt.Appendf(nil, "# %s\n\n", stem), v.fileMode); err != nil {
		return NoteMeta{}, err
	}
	v.syncTouched(abs)
	v.invalidateTextSearchCache()
	return v.readMeta(folder, abs)
}

// refuseOwnFolder refuses a destination in the main notes area that, with that
// area at the vault root, is in a folder its listing hides: the note would go
// straight to the trash, or nowhere to be seen. Letter case is ignored unless
// the user has a folder spelled that way, which the listing shows as theirs.
func (v *Vault) refuseOwnFolder(area, dir string) error {
	if filepath.Clean(area) != filepath.Clean(v.root) {
		return nil
	}
	rel, err := filepath.Rel(area, dir)
	if err != nil {
		return err
	}
	settings, err := v.GetSettings()
	if err != nil {
		return err
	}
	top, _, _ := strings.Cut(filepath.ToSlash(rel), "/")
	hidden := hiddenPrimaryRootNames(settings)
	taken := shouldHidePrimaryRootName(top, hidden)
	for name := range hidden {
		taken = taken || strings.EqualFold(name, top) && !v.hasRootFolder(top)
	}
	if !taken {
		return nil
	}
	return fmt.Errorf("%s %w", top, ErrOwnFolder)
}

// hasRootFolder reports a folder at the vault root spelled exactly like name.
func (v *Vault) hasRootFolder(name string) bool {
	entries, err := os.ReadDir(v.root)
	return err == nil && slices.ContainsFunc(entries, func(e os.DirEntry) bool { return e.Name() == name && e.IsDir() })
}

// CreateExcalidraw writes a new empty `.excalidraw` drawing under folder/subpath
// and returns its meta. Mirrors CreateNote but seeds an empty Excalidraw scene.
func (v *Vault) CreateExcalidraw(folder NoteFolder, title, subpath string) (NoteMeta, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !IsValidFolder(folder) {
		return NoteMeta{}, fmt.Errorf("invalid folder: %s", folder)
	}
	if title == "" {
		title = defaultTitle()
	}
	title = sanitizeFileStem(title)
	dir, err := v.folderRoot(folder)
	if err != nil {
		return NoteMeta{}, err
	}
	if subpath != "" {
		sub, err := SafeDestination(dir, subpath)
		if err != nil {
			return NoteMeta{}, err
		}
		dir = sub
	}
	if err := os.MkdirAll(dir, v.dirMode); err != nil {
		return NoteMeta{}, err
	}
	abs, err := uniquePath(dir, title, excalidrawExt)
	if err != nil {
		return NoteMeta{}, err
	}
	if err := writeNewFile(abs, []byte(emptyExcalidrawJSON), v.fileMode); err != nil {
		return NoteMeta{}, err
	}
	v.syncTouched(abs)
	v.invalidateTextSearchCache()
	return v.readMeta(folder, abs)
}

// ErrNoteNameTaken refuses a scoped rename that would not end at the path the
// client checked: another file has the name, or this server spells it differently.
var ErrNoteNameTaken = errors.New("a note cannot take that name here")

// RenameScope limits a rename for a client that sees only part of the vault
// (ZenNotes/znserver#123). The client knows what it may see; the server does not.
type RenameScope struct {
	// Path is where the note must end up. A rename that would land anywhere else, a
	// numbered name included, is refused with nothing changed.
	Path string
	// RewriteLinksIn are the only notes whose links may follow the new name. None
	// means no note is written to, never every note.
	RewriteLinksIn []string
}

func (v *Vault) RenameNote(rel, nextTitle string) (NoteMeta, error) {
	return v.RenameNoteWithin(rel, nextTitle, nil)
}

// RenameNoteWithin is RenameNote held to a scope; nil is the whole vault.
func (v *Vault) RenameNoteWithin(rel, nextTitle string, scope *RenameScope) (NoteMeta, error) {
	// Snapshot the vault before the rename (ListNotes takes its own read lock)
	// so inbound [[wikilinks]] still resolve to this note under its current name.
	notesBefore, err := v.ListNotes()
	if err != nil {
		return NoteMeta{}, err
	}
	meta, err := v.renameNoteFile(rel, nextTitle, scope)
	if err != nil {
		return NoteMeta{}, err
	}
	if meta.Path != rel {
		// ReadNote / WriteNote take their own locks, so this runs after the
		// rename's write lock has been released.
		v.rewriteInboundWikilinks(notesBefore, rel, meta.Title, scope)
	}
	return meta, nil
}

func (v *Vault) renameNoteFile(rel, nextTitle string, scope *RenameScope) (NoteMeta, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	abs, err := SafeJoin(v.root, rel)
	if err != nil {
		return NoteMeta{}, err
	}
	nextTitle = sanitizeFileStem(nextTitle)
	if nextTitle == "" {
		return NoteMeta{}, errors.New("empty title")
	}
	dir := filepath.Dir(abs)
	desired := filepath.Join(dir, nextTitle+noteExt(abs))
	newAbs := desired
	source, err := os.Stat(abs)
	if err != nil {
		return NoteMeta{}, err
	}
	if target, statErr := os.Stat(desired); statErr == nil {
		if !os.SameFile(source, target) {
			if newAbs, err = uniquePath(dir, nextTitle, noteExt(abs)); err != nil {
				return NoteMeta{}, err
			}
		}
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return NoteMeta{}, statErr
	}
	nextRel, err := filepath.Rel(v.root, newAbs)
	if err != nil {
		return NoteMeta{}, err
	}
	if scope != nil && filepath.ToSlash(nextRel) != scope.Path {
		return NoteMeta{}, ErrNoteNameTaken
	}
	oldComments, err := v.commentsPath(rel)
	if err != nil {
		return NoteMeta{}, err
	}
	nextComments, err := v.commentsPath(filepath.ToSlash(nextRel))
	if err != nil {
		return NoteMeta{}, err
	}
	folder, _ := v.folderOf(newAbs)
	var meta NoteMeta
	err = v.relocateFolderTrees([][2]string{{abs, newAbs}, {oldComments, nextComments}}, func() error {
		var readErr error
		meta, readErr = v.readMeta(folder, newAbs)
		return readErr
	})
	if err != nil {
		return NoteMeta{}, err
	}
	v.trashOriginsMovedLocked(abs, folder, newAbs, folder)
	v.invalidateTextSearchCache()
	return meta, nil
}

// rewriteInboundWikilinks rewrites every note that linked to the renamed note's
// old name so it points to the new title. Only notes that actually link to it
// are read and rewritten, and under a scope only the notes it names.
func (v *Vault) rewriteInboundWikilinks(notesBefore []NoteMeta, oldPath, newTitle string, scope *RenameScope) {
	var within map[string]bool
	if scope != nil {
		within = make(map[string]bool, len(scope.RewriteLinksIn))
		for _, p := range scope.RewriteLinksIn {
			within[p] = true
		}
	}
	for _, n := range notesBefore {
		if n.Path == oldPath || n.Folder == FolderTrash {
			continue
		}
		if scope != nil && !within[n.Path] {
			continue
		}
		linksToIt := false
		for _, t := range n.Wikilinks {
			target, _, _ := wikiSplitContent(t)
			if r, ok := wikiResolveTarget(notesBefore, target); ok && r.Path == oldPath {
				linksToIt = true
				break
			}
		}
		if !linksToIt {
			continue
		}
		content, err := v.ReadNote(n.Path)
		if err != nil {
			continue
		}
		body, changed := rewriteWikilinksForRename(content.Body, notesBefore, oldPath, newTitle)
		if changed > 0 {
			_, _ = v.WriteNote(n.Path, body)
		}
	}
}

func (v *Vault) DeleteNote(rel string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	abs, err := SafeJoin(v.root, rel)
	if err != nil {
		return err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return errors.New("use the folder action to delete a directory")
	}
	comments, err := v.commentsPath(rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(v.root, internalVaultDir), v.dirMode); err != nil {
		return err
	}
	temporary, err := os.MkdirTemp(filepath.Join(v.root, internalVaultDir), "note-delete-")
	if err != nil {
		return err
	}
	if err := v.relocateFolderTrees([][2]string{{abs, filepath.Join(temporary, "content")}, {comments, filepath.Join(temporary, "comments")}}, func() error { return nil }); err != nil {
		return err
	}
	if folder, ok := v.folderOf(abs); ok {
		v.trashOriginsNoteRemovedLocked(abs, folder)
	}
	v.invalidateTextSearchCache()
	// Cleanup cannot resurrect comments at a live note path.
	if err := os.RemoveAll(temporary); err != nil {
		log.Printf("note cleanup pending: %v", err)
	}
	return nil
}

// --- Trash / Restore / Archive / Unarchive / Duplicate / Move ---

func (v *Vault) MoveToTrash(rel string) (NoteMeta, error) {
	return v.moveBetweenFolders(rel, FolderTrash)
}

// RestoreFromTrash puts a trashed note back in the folder it was trashed from
// (the Archive or the Quick Notes, as .zennotes/trash-origins.json records it)
// or, with no entry, in the notes area, keeping its subfolder either way.
func (v *Vault) RestoreFromTrash(rel string) (NoteMeta, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	target := FolderInbox
	if abs, err := SafeJoin(v.root, rel); err == nil {
		if folder, ok := v.folderOf(abs); ok && folder == FolderTrash {
			target = restoreTarget(v.readTrashOriginsLocked(), v.vaultRelKey(abs))
		}
	}
	return v.moveBetweenFoldersLocked(rel, target)
}
func (v *Vault) ArchiveNote(rel string) (NoteMeta, error) {
	return v.moveBetweenFolders(rel, FolderArchive)
}
func (v *Vault) UnarchiveNote(rel string) (NoteMeta, error) {
	return v.moveBetweenFolders(rel, FolderInbox)
}

// folderSubpathOf returns the note's directory relative to its top-level
// folder root ("" when it sits at the folder root). Carried along on
// archive/trash moves so the reverse move restores the subfolder.
// Mirrors folderSubpathOf in apps/desktop/src/main/vault.ts.
func (v *Vault) folderSubpathOf(abs string) string {
	folder, ok := v.folderOf(abs)
	if !ok {
		return ""
	}
	sourceRoot, err := v.folderRoot(folder)
	if err != nil {
		return ""
	}
	relDir, err := filepath.Rel(sourceRoot, filepath.Dir(abs))
	if err != nil || relDir == "." || strings.HasPrefix(relDir, "..") || filepath.IsAbs(relDir) {
		return ""
	}
	return relDir
}

func (v *Vault) moveBetweenFolders(rel string, target NoteFolder) (NoteMeta, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.moveBetweenFoldersLocked(rel, target)
}

func (v *Vault) moveBetweenFoldersLocked(rel string, target NoteFolder) (NoteMeta, error) {
	abs, err := SafeJoin(v.root, rel)
	if err != nil {
		return NoteMeta{}, err
	}
	source, _ := v.folderOf(abs)
	title := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs))
	// Mirror the source subfolder in the destination so a round-trip
	// (archive → unarchive, trash → restore) puts the note back where
	// it came from instead of at the folder's top level.
	subpath := v.folderSubpathOf(abs)
	targetRoot, err := v.folderRoot(target)
	if err != nil {
		return NoteMeta{}, err
	}
	destDir := targetRoot
	if subpath != "" {
		destDir, err = SafeDestination(targetRoot, subpath)
		if err != nil {
			return NoteMeta{}, err
		}
	}
	if err := os.MkdirAll(destDir, v.dirMode); err != nil {
		return NoteMeta{}, err
	}
	newAbs, err := uniquePath(destDir, title, noteExt(abs))
	if err != nil {
		return NoteMeta{}, err
	}
	nextRel, err := filepath.Rel(v.root, newAbs)
	if err != nil {
		return NoteMeta{}, err
	}
	oldComments, err := v.commentsPath(rel)
	if err != nil {
		return NoteMeta{}, err
	}
	nextComments, err := v.commentsPath(filepath.ToSlash(nextRel))
	if err != nil {
		return NoteMeta{}, err
	}
	var meta NoteMeta
	err = v.relocateFolderTrees([][2]string{{abs, newAbs}, {oldComments, nextComments}}, func() error {
		var readErr error
		meta, readErr = v.readMeta(target, newAbs)
		return readErr
	})
	if err != nil {
		return NoteMeta{}, err
	}
	v.trashOriginsMovedLocked(abs, source, newAbs, target)
	v.invalidateTextSearchCache()
	return meta, nil
}

func (v *Vault) EmptyTrash() error {
	v.mu.Lock()
	defer v.mu.Unlock()
	trashDir, err := v.folderRoot(FolderTrash)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(v.root, trashDir)
	if err != nil {
		return err
	}
	comments, err := SafeJoin(v.commentsRoot(), rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(v.root, internalVaultDir), v.dirMode); err != nil {
		return err
	}
	temporary, err := os.MkdirTemp(filepath.Join(v.root, internalVaultDir), "trash-delete-")
	if err != nil {
		return err
	}
	if err := v.relocateFolderTrees([][2]string{{trashDir, filepath.Join(temporary, "content")}, {comments, filepath.Join(temporary, "comments")}}, func() error { return nil }); err != nil {
		return err
	}
	v.trashOriginsFolderRemovedLocked(trashDir)
	v.invalidateTextSearchCache()
	if err := os.RemoveAll(temporary); err != nil {
		log.Printf("trash cleanup pending: %v", err)
	}
	return nil
}

func (v *Vault) DuplicateNote(rel string) (NoteMeta, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	abs, err := SafeJoin(v.root, rel)
	if err != nil {
		return NoteMeta{}, err
	}
	folder, _ := v.folderOf(abs)
	title := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs)) + " copy"
	newAbs, err := uniquePath(filepath.Dir(abs), sanitizeFileStem(title), noteExt(abs))
	if err != nil {
		return NoteMeta{}, err
	}
	if err := copyFile(abs, newAbs, v.fileMode); err != nil {
		return NoteMeta{}, err
	}
	v.syncTouched(newAbs)
	v.invalidateTextSearchCache()
	meta, err := v.readMeta(folder, newAbs)
	if err != nil {
		return NoteMeta{}, err
	}
	if err := v.copyNoteCommentsLocked(rel, meta.Path); err != nil {
		return NoteMeta{}, err
	}
	return meta, nil
}

func (v *Vault) MoveNote(rel string, target NoteFolder, targetSubpath string) (NoteMeta, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	abs, err := SafeJoin(v.root, rel)
	if err != nil {
		return NoteMeta{}, err
	}
	if !IsValidFolder(target) {
		return NoteMeta{}, fmt.Errorf("invalid folder: %s", target)
	}
	source, _ := v.folderOf(abs)
	destDir, err := v.folderRoot(target)
	if err != nil {
		return NoteMeta{}, err
	}
	if targetSubpath != "" {
		sub, err := SafeDestination(destDir, targetSubpath)
		if err != nil {
			return NoteMeta{}, err
		}
		destDir = sub
	}
	if err := os.MkdirAll(destDir, v.dirMode); err != nil {
		return NoteMeta{}, err
	}
	title := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs))
	newAbs, err := uniquePath(destDir, title, noteExt(abs))
	if err != nil {
		return NoteMeta{}, err
	}
	nextRel, err := filepath.Rel(v.root, newAbs)
	if err != nil {
		return NoteMeta{}, err
	}
	oldComments, err := v.commentsPath(rel)
	if err != nil {
		return NoteMeta{}, err
	}
	nextComments, err := v.commentsPath(filepath.ToSlash(nextRel))
	if err != nil {
		return NoteMeta{}, err
	}
	var meta NoteMeta
	err = v.relocateFolderTrees([][2]string{{abs, newAbs}, {oldComments, nextComments}}, func() error {
		var readErr error
		meta, readErr = v.readMeta(target, newAbs)
		return readErr
	})
	if err != nil {
		return NoteMeta{}, err
	}
	v.trashOriginsMovedLocked(abs, source, newAbs, target)
	v.invalidateTextSearchCache()
	return meta, nil
}

// --- Folders ---

func (v *Vault) CreateFolder(folder NoteFolder, subpath string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !IsValidFolder(folder) {
		return fmt.Errorf("invalid folder: %s", folder)
	}
	base, err := v.folderRoot(folder)
	if err != nil {
		return err
	}
	abs, err := SafeDestination(base, subpath)
	if err != nil {
		return err
	}
	return os.MkdirAll(abs, v.dirMode)
}

// relocateFolderTrees keeps content and its parallel comment tree together.
func (v *Vault) relocateFolderTrees(moves [][2]string, persistSettings func() error) error {
	present := make([][2]string, 0, len(moves))
	for _, move := range moves {
		source, err := os.Stat(move[0])
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if target, err := os.Stat(move[1]); err == nil {
			if source == nil || !os.SameFile(source, target) {
				return errors.New("destination folder or its comments already exist")
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if source != nil {
			present = append(present, move)
		}
	}
	moved := make([][2]string, 0, len(present))
	rollback := func(cause error) error {
		failures := []error{cause}
		for i := len(moved) - 1; i >= 0; i-- {
			if err := os.Rename(moved[i][1], moved[i][0]); err != nil {
				failures = append(failures, err)
			} else if err := rebaseMovedLink(moved[i][1], moved[i][0]); err != nil {
				failures = append(failures, err)
			}
		}
		if len(failures) > 1 {
			return fmt.Errorf("FOLDER_STATE_UNCERTAIN: Folder change could not be rolled back; reload the vault before editing: %w", errors.Join(failures...))
		}
		return cause
	}
	for _, move := range present {
		if err := os.MkdirAll(filepath.Dir(move[1]), v.dirMode); err != nil {
			return rollback(err)
		}
		if err := os.Rename(move[0], move[1]); err != nil {
			return rollback(err)
		}
		moved = append(moved, move)
		// A relative link keeps pointing where it did (see rebaseMovedLink).
		if err := rebaseMovedLink(move[0], move[1]); err != nil {
			return rollback(err)
		}
	}
	if err := persistSettings(); err != nil {
		return rollback(err)
	}
	// One move per item, each keeping its id: a rename, trash, archive or
	// folder rename. A delete moves into a scratch folder under .zennotes/
	// that sync does not carry, so its items come out as deletes.
	v.syncMovedMany(present)
	return nil
}

func (v *Vault) RenameFolder(folder NoteFolder, oldSub, newSub string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	base, err := v.folderRoot(folder)
	if err != nil {
		return "", err
	}
	oldAbs, err := SafeJoin(base, oldSub)
	if err != nil {
		return "", err
	}
	newAbs, err := SafeDestination(base, newSub)
	if err != nil {
		return "", err
	}
	if oldAbs == base {
		return "", errors.New("refusing to rename top-level folder")
	}
	if _, err := os.Stat(oldAbs); err != nil {
		return "", err
	}
	if strings.HasPrefix(newAbs+string(filepath.Separator), oldAbs+string(filepath.Separator)) && newAbs != oldAbs {
		return "", errors.New("cannot move a folder into itself")
	}
	oldRel, _ := filepath.Rel(v.root, oldAbs)
	newRel, _ := filepath.Rel(v.root, newAbs)
	oldComments, err := SafeJoin(v.commentsRoot(), oldRel)
	if err != nil {
		return "", err
	}
	newComments, err := SafeJoin(v.commentsRoot(), newRel)
	if err != nil {
		return "", err
	}
	settings, err := v.GetSettings()
	if err != nil {
		return "", err
	}
	oldVaultRel, _ := filepath.Rel(v.root, oldAbs)
	newVaultRel, _ := filepath.Rel(v.root, newAbs)
	err = v.relocateFolderTrees([][2]string{{oldAbs, newAbs}, {oldComments, newComments}}, func() error {
		next := settings
		next.FolderIcons = rewriteFolderIconsForRename(settings.FolderIcons, folder, oldSub, newSub)
		next.FolderColors = rewriteFolderColorsForRename(settings.FolderColors, folder, oldSub, newSub)
		// The Tasks folder lists name on-disk paths, so they follow the folder.
		next.Tasks = rewriteTasksFoldersForRename(settings.Tasks, filepath.ToSlash(oldVaultRel), filepath.ToSlash(newVaultRel))
		// So does the template folder (#1024).
		next.Templates = rewriteTemplateFolderForRename(settings.Templates, filepath.ToSlash(oldVaultRel), filepath.ToSlash(newVaultRel))
		oldInArea, _ := filepath.Rel(base, oldAbs)
		newInArea, _ := filepath.Rel(base, newAbs)
		next.OneLine = rewriteOneLineForRename(settings.OneLine, folder, filepath.ToSlash(oldInArea), filepath.ToSlash(newInArea))
		_, err := v.setSettingsLocked(next)
		return err
	})
	if err != nil {
		return "", err
	}
	if folder == FolderTrash {
		v.trashOriginsMovedLocked(oldAbs, FolderTrash, newAbs, FolderTrash)
	}
	v.invalidateTextSearchCache()
	rel, _ := filepath.Rel(base, newAbs)
	return filepath.ToSlash(rel), nil
}

func (v *Vault) DeleteFolder(folder NoteFolder, subpath string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	base, err := v.folderRoot(folder)
	if err != nil {
		return err
	}
	abs, err := SafeJoin(base, subpath)
	if err != nil {
		return err
	}
	if abs == base {
		return errors.New("refusing to delete top-level folder")
	}
	rel, _ := filepath.Rel(v.root, abs)
	comments, err := SafeJoin(v.commentsRoot(), rel)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(v.root, internalVaultDir), v.dirMode); err != nil {
		return err
	}
	temporary, err := os.MkdirTemp(filepath.Join(v.root, internalVaultDir), "folder-delete-")
	if err != nil {
		return err
	}
	settings, err := v.GetSettings()
	if err != nil {
		return err
	}
	err = v.relocateFolderTrees([][2]string{{abs, filepath.Join(temporary, "content")}, {comments, filepath.Join(temporary, "comments")}}, func() error {
		next := settings
		next.FolderIcons = removeFolderIcons(settings.FolderIcons, folder, subpath)
		next.FolderColors = removeFolderColors(settings.FolderColors, folder, subpath)
		_, err := v.setSettingsLocked(next)
		return err
	})
	if err != nil {
		return err
	}
	if folder == FolderTrash {
		v.trashOriginsFolderRemovedLocked(abs)
	}
	v.invalidateTextSearchCache()
	// Cleanup cannot resurrect comments at a live note path.
	if err := os.RemoveAll(temporary); err != nil {
		log.Printf("folder cleanup pending: %v", err)
	}
	return nil
}

func (v *Vault) DuplicateFolder(folder NoteFolder, subpath string) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	base, err := v.folderRoot(folder)
	if err != nil {
		return "", err
	}
	src, err := SafeJoin(base, subpath)
	if err != nil {
		return "", err
	}
	parent := filepath.Dir(src)
	baseName := filepath.Base(src) + " copy"
	dst, err := uniqueDir(parent, baseName)
	if err != nil {
		return "", err
	}
	if err := copyDir(src, dst, v.fileMode, v.dirMode); err != nil {
		v.syncTreeTouched(dst)
		return "", err
	}
	v.syncTreeTouched(dst)
	v.invalidateTextSearchCache()
	settings, err := v.GetSettings()
	if err != nil {
		return "", err
	}
	rel, _ := filepath.Rel(base, dst)
	relPath := filepath.ToSlash(rel)
	// Start from the whole settings, as RenameFolder and DeleteFolder do: a
	// literal naming the fields to keep dropped every field it did not name,
	// the inbox remap and the display name among them. A duplicated folder
	// isn't auto-favorited, so favorites pass through unchanged.
	next := settings
	next.FolderIcons = duplicateFolderIcons(settings.FolderIcons, folder, subpath, relPath)
	next.FolderColors = duplicateFolderColors(settings.FolderColors, folder, subpath, relPath)
	_, err = v.setSettingsLocked(next)
	if err != nil {
		return "", err
	}
	return relPath, nil
}

// --- Tasks ---

func (v *Vault) ScanTasks() ([]Task, error) {
	return v.ScanTasksWith(ParseTasksOptions{})
}

// ScanTasksWith is ScanTasks honoring options: IncludeExcluded scans past
// the vault-level folder lists (the excluded folders and the Task folders,
// #962) and the note-level frontmatter `tasks:` opt-out (#458).
func (v *Vault) ScanTasksWith(opts ParseTasksOptions) ([]Task, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	settings, err := v.GetSettings()
	if err != nil {
		return nil, err
	}
	// The template folder (#1024) rides with the excluded folders: its
	// checkboxes are placeholders for the notes it will make.
	excluded, included := tasksFolderLists(settings)
	if opts.IncludeExcluded {
		excluded = nil
		included = nil
	}
	hiddenRootNames := hiddenPrimaryRootNames(settings)
	all := []Task{}
	for _, folder := range []NoteFolder{FolderInbox, FolderQuick, FolderArchive} {
		folderRoot, err := v.folderRoot(folder)
		if err != nil {
			return nil, err
		}
		isPrimaryRoot := folder == FolderInbox && filepath.Clean(folderRoot) == filepath.Clean(v.root)
		_ = filepath.WalkDir(folderRoot, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".") && path != folderRoot {
					return filepath.SkipDir
				}
				// Not skipped, for the same reason as ListNotes: a database's
				// record pages are notes, and a task written in one counts. The
				// desktop scans tasks straight off its note list, so skipping here
				// would have the two disagree about what a note is (#527).
				if isPrimaryRoot && path != folderRoot {
					parent := filepath.Dir(path)
					if filepath.Clean(parent) == filepath.Clean(folderRoot) {
						if shouldHidePrimaryRootName(d.Name(), hiddenRootNames) {
							return filepath.SkipDir
						}
					}
				}
				return nil
			}
			if isPrimaryRoot {
				parent := filepath.Dir(path)
				if filepath.Clean(parent) == filepath.Clean(folderRoot) {
					if shouldHidePrimaryRootName(d.Name(), hiddenRootNames) {
						return nil
					}
				}
			}
			if !strings.EqualFold(filepath.Ext(d.Name()), ".md") {
				return nil
			}
			rel, _ := filepath.Rel(v.root, path)
			relPosix := filepath.ToSlash(rel)
			// Before the read: with Task folders set, most of a vault is
			// outside them and never needs opening.
			if isPathExcludedFromTasks(relPosix, excluded, included) {
				return nil
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return nil
			}
			title := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
			tasks := ParseTasksWith(relPosix, title, folder, string(body), opts)
			all = append(all, tasks...)
			return nil
		})
	}
	return all, nil
}

func (v *Vault) ScanTasksForPath(rel string) ([]Task, error) {
	return v.ScanTasksForPathWith(rel, ParseTasksOptions{})
}

// ScanTasksForPathWith is ScanTasksForPath honoring options. IncludeExcluded
// scans past the excluded-folders list and the frontmatter `tasks:` opt-out
// (never the trash gate): the remote task-toggle flow re-parses through here,
// and an explicitly-named task id is an explicit ask.
func (v *Vault) ScanTasksForPathWith(rel string, opts ParseTasksOptions) ([]Task, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	abs, err := SafeJoin(v.root, rel)
	if err != nil {
		return nil, err
	}
	body, err := os.ReadFile(abs)
	if err != nil {
		return nil, err
	}
	// Same gates as the full scan, or a single-note rescan would resurrect
	// tasks the walker skips: trashed and unclassifiable notes contribute
	// nothing (mirrors the desktop's LIVE_FOLDERS check), and neither do notes
	// under an excluded folder (#458), outside the Task folders (#962) or in
	// the template folder (#1024). The caller uses the empty result to drop
	// stale rows.
	folder, ok := v.folderOf(abs)
	if !ok || folder == FolderTrash {
		return []Task{}, nil
	}
	relPosix := filepath.ToSlash(rel)
	if !opts.IncludeExcluded {
		settings, err := v.GetSettings()
		if err != nil {
			return nil, err
		}
		excluded, included := tasksFolderLists(settings)
		if isPathExcludedFromTasks(relPosix, excluded, included) {
			return []Task{}, nil
		}
	}
	title := strings.TrimSuffix(filepath.Base(abs), filepath.Ext(abs))
	return ParseTasksWith(relPosix, title, folder, string(body), opts), nil
}

// --- Text search ---

func (v *Vault) SearchCapabilities() TextSearchCapabilities {
	return TextSearchCapabilities{Ripgrep: false, Fzf: false}
}

func (v *Vault) textSearchFilesLocked() (uint64, []textSearchFile, error) {
	h := fnv.New64a()
	files := []textSearchFile{}
	settings, err := v.GetSettings()
	if err != nil {
		return 0, nil, err
	}
	hiddenRootNames := hiddenPrimaryRootNames(settings)
	for _, folder := range []NoteFolder{FolderInbox, FolderQuick, FolderArchive} {
		folderRoot, err := v.folderRoot(folder)
		if err != nil {
			return 0, nil, err
		}
		cleanFolderRoot := filepath.Clean(folderRoot)
		isPrimaryRoot := folder == FolderInbox && cleanFolderRoot == filepath.Clean(v.root)
		fmt.Fprintf(h, "folder\x00%s\x00%s\x00%t\x00", folder, filepath.ToSlash(cleanFolderRoot), isPrimaryRoot)
		_ = filepath.WalkDir(folderRoot, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return nil
			}
			if d.IsDir() {
				if strings.HasPrefix(d.Name(), ".") && path != folderRoot {
					return filepath.SkipDir
				}
				if isPrimaryRoot && path != folderRoot {
					parent := filepath.Dir(path)
					if filepath.Clean(parent) == cleanFolderRoot {
						if shouldHidePrimaryRootName(d.Name(), hiddenRootNames) {
							return filepath.SkipDir
						}
					}
				}
				return nil
			}
			if isPrimaryRoot {
				parent := filepath.Dir(path)
				if filepath.Clean(parent) == cleanFolderRoot {
					if shouldHidePrimaryRootName(d.Name(), hiddenRootNames) {
						return nil
					}
				}
			}
			if !strings.EqualFold(filepath.Ext(d.Name()), ".md") {
				return nil
			}
			info, err := d.Info()
			if err != nil {
				return nil
			}
			rel, _ := filepath.Rel(v.root, path)
			relPosix := filepath.ToSlash(rel)
			title := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
			modNano := info.ModTime().UnixNano()
			size := info.Size()
			fmt.Fprintf(h, "file\x00%s\x00%s\x00%d\x00%d\x00", folder, relPosix, size, modNano)
			files = append(files, textSearchFile{
				abs:      path,
				relPosix: relPosix,
				title:    title,
				folder:   folder,
			})
			return nil
		})
	}
	return h.Sum64(), files, nil
}

func (v *Vault) textSearchCandidatesLocked() ([]textSearchCandidate, error) {
	signature, files, err := v.textSearchFilesLocked()
	if err != nil {
		return nil, err
	}

	v.searchCacheMu.Lock()
	if v.searchCache != nil && v.searchCache.signature == signature {
		candidates := v.searchCache.candidates
		v.searchCacheMu.Unlock()
		return candidates, nil
	}
	v.searchCacheMu.Unlock()

	groups := make([][]textSearchCandidate, len(files))
	limit := noteMetaReadLimit
	if len(files) < limit {
		limit = len(files)
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	for index, file := range files {
		wg.Add(1)
		go func(index int, file textSearchFile) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			body, err := os.ReadFile(file.abs)
			if err != nil {
				return
			}
			lines := strings.Split(string(body), "\n")
			offset := 0
			candidates := make([]textSearchCandidate, 0, len(lines))
			for i, line := range lines {
				collapsed := wsCollapseRe.ReplaceAllString(line, " ")
				collapsed = strings.TrimSpace(collapsed)
				if len(collapsed) > 220 {
					collapsed = collapsed[:220]
				}
				candidates = append(candidates, textSearchCandidate{
					match: TextSearchMatch{
						Path:       file.relPosix,
						Title:      file.title,
						Folder:     file.folder,
						LineNumber: i + 1,
						Offset:     offset,
						LineText:   collapsed,
					},
					lineLower: strings.ToLower(line),
				})
				offset += len(line) + 1
			}
			groups[index] = candidates
		}(index, file)
	}
	wg.Wait()

	candidates := []textSearchCandidate{}
	for _, group := range groups {
		candidates = append(candidates, group...)
	}

	v.searchCacheMu.Lock()
	if v.searchCache != nil && v.searchCache.signature == signature {
		candidates = v.searchCache.candidates
	} else {
		v.searchCache = &textSearchCache{
			signature:  signature,
			candidates: candidates,
		}
	}
	v.searchCacheMu.Unlock()

	return candidates, nil
}

// DefaultTextSearchLimit is how many matches a search returns unless told otherwise,
// and MaxTextSearchLimit the most it may be told.
const (
	DefaultTextSearchLimit = 200
	MaxTextSearchLimit     = 50000
)

func (v *Vault) SearchText(query string) ([]TextSearchMatch, error) {
	return v.SearchTextUpTo(query, DefaultTextSearchLimit)
}

// SearchTextUpTo is SearchText returning at most limit matches.
func (v *Vault) SearchTextUpTo(query string, limit int) ([]TextSearchMatch, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	query = strings.TrimSpace(query)
	if query == "" {
		return []TextSearchMatch{}, nil
	}
	needle := strings.ToLower(query)
	candidates, err := v.textSearchCandidatesLocked()
	if err != nil {
		return nil, err
	}
	// Template notes (#1024) are placeholders nobody is searching for. They
	// are skipped here rather than left out of the cache, so the cached
	// candidates stay valid when the setting moves, and before the cap, so
	// the 200 matches are spent on real notes.
	settings, err := v.GetSettings()
	if err != nil {
		return nil, err
	}
	templateFolder := resolveTemplateFolder(settings)
	out := []TextSearchMatch{}
	for _, candidate := range candidates {
		if !strings.Contains(candidate.lineLower, needle) {
			continue
		}
		if isPathInTemplateFolder(candidate.match.Path, templateFolder) {
			continue
		}
		out = append(out, candidate.match)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

// --- Assets upload + raw serving ---

// ImportAsset writes raw bytes into the unified assets/ folder and returns
// the vault-relative markdown snippet to embed. The destination
// mirrors the desktop importFiles/importPastedImage (#377): uploads used to
// land at the vault root, which in Vault Root mode dumped them right next to
// the notes.
// notePath is no longer read: the link is vault-relative now, so where the note
// lives does not change what gets written. It stays in the signature because
// the HTTP handler and clients still send it.
func (v *Vault) ImportAsset(notePath, filename string, body io.Reader) (ImportedAsset, error) {
	_ = notePath
	v.mu.Lock()
	defer v.mu.Unlock()
	// The name is fixed, but a link here sends every upload somewhere else.
	// The listings do not walk a linked folder, so what lands there is not
	// listed as an attachment anyway.
	assetsAbs, err := SafeDestination(v.root, AssetsDir)
	if err != nil {
		return ImportedAsset{}, err
	}
	if err := os.MkdirAll(assetsAbs, v.dirMode); err != nil {
		return ImportedAsset{}, err
	}
	safeName := sanitizeFileName(filename)
	if safeName == "" {
		safeName = "file"
	}
	ext := filepath.Ext(safeName)
	stem := strings.TrimSuffix(safeName, ext)
	abs, err := uniquePath(assetsAbs, stem, ext)
	if err != nil {
		return ImportedAsset{}, err
	}
	f, err := os.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_EXCL, v.fileMode)
	if err != nil {
		return ImportedAsset{}, err
	}
	cleanupPartial := func() {
		_ = f.Close()
		_ = os.Remove(abs)
	}
	limited := io.LimitReader(body, v.maxAssetBytes+1)
	written, err := io.Copy(f, limited)
	if err != nil {
		cleanupPartial()
		return ImportedAsset{}, err
	}
	if written > v.maxAssetBytes {
		cleanupPartial()
		return ImportedAsset{}, ErrAssetTooLarge
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(abs)
		return ImportedAsset{}, err
	}
	// Text attachments (an SVG, a CSV) are text items to sync; binaries are
	// left out until attachments join the offline copy.
	v.syncTouched(abs)
	relFromRoot, err := filepath.Rel(v.root, abs)
	if err != nil {
		return ImportedAsset{}, err
	}
	rel := filepath.ToSlash(relFromRoot)
	kind := kindForExt(strings.ToLower(filepath.Ext(abs)))
	markdown := makeAssetMarkdown(rel, kind, filepath.Base(abs))
	return ImportedAsset{
		Name:     filepath.Base(abs),
		Path:     rel,
		Markdown: markdown,
		Kind:     kind,
	}, nil
}

func (v *Vault) AssetAbsPath(rel string) (string, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()
	return SafeJoin(v.root, rel)
}

// RenameAsset renames an asset file in place (same directory), mirroring the
// desktop renameAsset. It refuses internal files and markdown notes, and
// handles a case-only rename on case-insensitive filesystems. (#379) Every
// note that referenced the asset is then rewritten to its new name, the way
// RenameNote handles inbound wikilinks. (#785)
func (v *Vault) RenameAsset(rel, nextName string) (AssetMeta, error) {
	// Snapshot before the move (both listings take their own read locks) so
	// references still resolve to the asset under its current name; they are
	// rewritten after the rename's write lock has been released.
	assetsBefore, _ := v.ListAssets()
	notesBefore, _ := v.ListNotes()
	meta, oldRel, err := v.renameAssetFile(rel, nextName)
	if err != nil {
		return AssetMeta{}, err
	}
	if meta.Path != oldRel {
		v.rewriteAssetReferences(notesBefore, assetsBefore, oldRel, meta.Path)
	}
	return meta, nil
}

// renameAssetFile is the locked file move behind RenameAsset. It returns the
// new meta and the asset's vault-relative path before the move.
func (v *Vault) renameAssetFile(rel, nextName string) (AssetMeta, string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	srcAbs, err := v.assertAssetFile(rel)
	if err != nil {
		return AssetMeta{}, "", err
	}
	before, err := v.assetMetaForAbs(srcAbs)
	if err != nil {
		return AssetMeta{}, "", err
	}
	cleanName, err := cleanAssetFilename(nextName)
	if err != nil {
		return AssetMeta{}, "", err
	}
	destAbs := filepath.Join(filepath.Dir(srcAbs), cleanName)
	if destAbs != srcAbs {
		if dstInfo, statErr := os.Stat(destAbs); statErr == nil {
			// Something is already at the destination. Allow it only when it is
			// literally the same file (case-only rename on a case-insensitive
			// filesystem), routing through a temp name; otherwise it collides.
			srcInfo, srcErr := os.Stat(srcAbs)
			if srcErr != nil {
				return AssetMeta{}, "", srcErr
			}
			if !os.SameFile(dstInfo, srcInfo) {
				return AssetMeta{}, "", fmt.Errorf("an asset named %q already exists in this folder", cleanName)
			}
			tmp := srcAbs + ".zenrename.tmp"
			if err := os.Rename(srcAbs, tmp); err != nil {
				return AssetMeta{}, "", err
			}
			if err := os.Rename(tmp, destAbs); err != nil {
				return AssetMeta{}, "", err
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			return AssetMeta{}, "", statErr
		} else if err := os.Rename(srcAbs, destAbs); err != nil {
			return AssetMeta{}, "", err
		}
		v.syncMoved(srcAbs, destAbs)
	}
	meta, err := v.assetMetaForAbs(destAbs)
	return meta, before.Path, err
}

// MoveAsset moves an asset file into targetDir (vault-relative; empty means the
// unified assets/ folder), mirroring the desktop moveAsset. The filename is made
// unique in the destination. (#379) Every note that referenced the asset is
// then re-targeted to its new location, like RenameAsset. (#785)
func (v *Vault) MoveAsset(rel, targetDir string) (AssetMeta, error) {
	assetsBefore, _ := v.ListAssets()
	notesBefore, _ := v.ListNotes()
	meta, oldRel, err := v.moveAssetFile(rel, targetDir)
	if err != nil {
		return AssetMeta{}, err
	}
	if meta.Path != oldRel {
		v.rewriteAssetReferences(notesBefore, assetsBefore, oldRel, meta.Path)
	}
	return meta, nil
}

// moveAssetFile is the locked file move behind MoveAsset. It returns the new
// meta and the asset's vault-relative path before the move.
func (v *Vault) moveAssetFile(rel, targetDir string) (AssetMeta, string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	srcAbs, err := v.assertAssetFile(rel)
	if err != nil {
		return AssetMeta{}, "", err
	}
	before, err := v.assetMetaForAbs(srcAbs)
	if err != nil {
		return AssetMeta{}, "", err
	}
	destDir, err := v.cleanAssetTargetDir(targetDir)
	if err != nil {
		return AssetMeta{}, "", err
	}
	if err := os.MkdirAll(destDir, v.dirMode); err != nil {
		return AssetMeta{}, "", err
	}
	if filepath.Clean(destDir) == filepath.Clean(filepath.Dir(srcAbs)) {
		return before, before.Path, nil
	}
	name := filepath.Base(srcAbs)
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	destAbs, err := uniquePath(destDir, stem, ext)
	if err != nil {
		return AssetMeta{}, "", err
	}
	if err := os.Rename(srcAbs, destAbs); err != nil {
		return AssetMeta{}, "", err
	}
	v.syncMoved(srcAbs, destAbs)
	meta, err := v.assetMetaForAbs(destAbs)
	return meta, before.Path, err
}

// assertAssetFile validates rel points at an existing, editable asset file and
// returns its safe absolute path. Assumes the caller holds v.mu.
func (v *Vault) assertAssetFile(rel string) (string, error) {
	trimmed := strings.Trim(strings.TrimSpace(filepath.ToSlash(rel)), "/")
	if trimmed == "" {
		return "", errors.New("asset path is required")
	}
	for _, part := range strings.Split(trimmed, "/") {
		if part == internalVaultDir {
			return "", errors.New("cannot modify internal ZenNotes files")
		}
	}
	if strings.EqualFold(filepath.Ext(trimmed), ".md") {
		return "", errors.New("use note actions to modify markdown notes")
	}
	abs, err := SafeJoin(v.root, trimmed)
	if err != nil {
		return "", err
	}
	info, err := os.Stat(abs)
	if err != nil {
		return "", err
	}
	if info.IsDir() {
		return "", errors.New("asset path is not a file")
	}
	return abs, nil
}

// cleanAssetTargetDir resolves a vault-relative destination directory for a
// move. Empty resolves to the unified assets/ folder. Assumes caller holds v.mu.
func (v *Vault) cleanAssetTargetDir(targetDir string) (string, error) {
	normalized := strings.Trim(strings.TrimSpace(filepath.ToSlash(targetDir)), "/")
	if normalized == "" {
		return SafeDestination(v.root, AssetsDir)
	}
	for _, part := range strings.Split(normalized, "/") {
		if part == internalVaultDir {
			return "", errors.New("cannot move assets into internal ZenNotes files")
		}
	}
	return SafeDestination(v.root, normalized)
}

func (v *Vault) assetMetaForAbs(abs string) (AssetMeta, error) {
	info, err := os.Stat(abs)
	if err != nil {
		return AssetMeta{}, err
	}
	rel, err := filepath.Rel(v.root, abs)
	if err != nil {
		return AssetMeta{}, err
	}
	name := filepath.Base(abs)
	return AssetMeta{
		Path:         filepath.ToSlash(rel),
		Name:         name,
		Kind:         kindForExt(strings.ToLower(filepath.Ext(name))),
		SiblingOrder: 0,
		Size:         info.Size(),
		UpdatedAt:    info.ModTime().UnixMilli(),
	}, nil
}

func cleanAssetFilename(name string) (string, error) {
	raw := strings.TrimSpace(name)
	if strings.ContainsAny(raw, "/\\") {
		return "", errors.New("use only a file name")
	}
	trimmed := filepath.Base(raw)
	if trimmed == "" || trimmed == "." || trimmed == ".." {
		return "", errors.New("asset name is required")
	}
	if strings.EqualFold(filepath.Ext(trimmed), ".md") {
		return "", errors.New("use note actions for markdown notes")
	}
	return trimmed, nil
}

// makeAssetMarkdown mirrors the desktop markdownForImportedAsset: everything is
// linked by VAULT-relative path, an image, PDF, audio or video file as an embed
// the note shows in place (a picture, a document, a player) and anything else
// as a markdown link, which is the single form every client now writes. The
// link used to be relative to the note, so it broke as soon as the note moved
// to another depth (nothing rewrites relative asset paths on move), and media
// used to be a bare link, so an attached video showed only its file name.
func makeAssetMarkdown(vaultRelPath, kind, name string) string {
	switch kind {
	case "image", "pdf", "audio", "video":
		return "![[" + vaultRelPath + "]]"
	}
	dest := "<" + strings.ReplaceAll(vaultRelPath, ">", "%3E") + ">"
	return "[" + name + "](" + dest + ")"
}

// --- Misc helpers ---

var forbiddenFilenameChars = []string{"/", "\\", ":", "*", "?", "\"", "<", ">", "|"}

// maxFileStemBytes keeps a name inside the 255 bytes most filesystems allow, with
// room for a copy number and an extension.
const maxFileStemBytes = 200

// capFileStem shortens a name to maxFileStemBytes without splitting a character.
func capFileStem(stem string) string {
	if len(stem) <= maxFileStemBytes {
		return stem
	}
	cut := maxFileStemBytes
	for cut > 0 && !utf8.RuneStart(stem[cut]) {
		cut--
	}
	return strings.TrimSpace(stem[:cut])
}

func sanitizeFileStem(title string) string {
	t := title
	for _, c := range forbiddenFilenameChars {
		t = strings.ReplaceAll(t, c, "")
	}
	t = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, t)
	t = capFileStem(strings.TrimSpace(t))
	if t == "" {
		t = defaultTitle()
	}
	return t
}

func sanitizeFileName(name string) string {
	leaf := filepath.Base(name)
	safe := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune("\\/:%*?\"<>|[]#^", r) {
			return '-'
		}
		return r
	}, leaf)
	safe = strings.Join(strings.Fields(safe), " ")
	if safe == "." || safe == ".." {
		return ""
	}
	if len(safe) > maxFileStemBytes {
		ext := filepath.Ext(safe)
		if len(ext) > 32 {
			ext = ""
		}
		safe = capFileStem(strings.TrimSuffix(safe, ext)) + ext
	}
	return safe
}

func defaultTitle() string {
	return "Untitled-" + time.Now().Format("2006-01-02-150405")
}

// maxUniqueAttempts bounds the search for a free name, which runs under the vault's
// lock.
const maxUniqueAttempts = 10000

// uniquePath finds a name nothing is using. Lstat, because a dangling link
// reads as free to Stat and a create would then write through it, to wherever
// the link names. Any answer but "exists" or "does not exist" (a name too long, a
// folder it cannot read) stops the search: the next number would get the same answer.
func uniquePath(dir, stem, ext string) (string, error) {
	candidate := filepath.Join(dir, stem+ext)
	for i := 2; i <= maxUniqueAttempts; i++ {
		if _, err := os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			return candidate, nil
		} else if err != nil {
			return "", err
		}
		candidate = filepath.Join(dir, fmt.Sprintf("%s %d%s", stem, i, ext))
	}
	return "", fmt.Errorf("no free name for %q after %d tries", stem+ext, maxUniqueAttempts)
}

// writeNewFile creates a file that must not already exist. O_EXCL also refuses
// a link in that place, whatever it names.
func writeNewFile(abs string, data []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(abs)
		return err
	}
	return f.Close()
}

func uniqueDir(parent, base string) (string, error) {
	return uniquePath(parent, base, "")
}

func copyFile(src, dst string, mode fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}

func copyDir(src, dst string, fileMode, dirMode fs.FileMode) error {
	return filepath.WalkDir(src, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return ErrPathEscape
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, dirMode)
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("unsupported file type in folder copy: %s", path)
		}
		return copyFile(path, target, fileMode)
	})
}

const welcomeNote = `# Welcome to ZenNotes

ZenNotes keeps your notes as plain markdown files. Press ` + "`?`" + ` to see the
keybinding cheat sheet, or start typing to begin.

- Notes live in ` + "`inbox/`" + `, ` + "`quick/`" + `, ` + "`archive/`" + `, and ` + "`trash/`" + `.
- Every word you write stays on disk, under your control.
- Vim motions are on by default.
`
