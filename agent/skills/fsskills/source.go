// Copyright (c) Microsoft. All rights reserved.

package fsskills

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/microsoft/agent-framework-go/agent/skills"
	"github.com/microsoft/agent-framework-go/internal/telemetry"
)

const (
	skillFileName      = "SKILL.md"
	defaultSearchDepth = 2

	rootFSPropertyKey = "fsskills.rootFS"

	// defaultFileScriptSchema is the JSON schema for file-based script arguments.
	// File-based scripts receive a positional CLI-style string array, matching
	// the .NET AgentFileSkillScript default schema.
	defaultFileScriptSchema = `{"type":"array","items":{"type":"string"}}`
)

var (
	defaultResourceExtensions = []string{".md", ".json", ".yaml", ".yml", ".csv", ".xml", ".txt"}
	defaultScriptExtensions   = []string{".py", ".js", ".sh", ".ps1", ".cs", ".csx"}
)

var (
	knownFrontmatterFields = map[string]string{
		"name":          "name",
		"description":   "description",
		"license":       "license",
		"compatibility": "compatibility",
		"metadata":      "metadata",
		"allowed-tools": "allowed-tools",
	}
	frontmatterRegex          = regexp.MustCompile(`(?ms)\A^---\s*$(.+?)^---\s*$`)
	yamlKeyValueRegex         = regexp.MustCompile(`(?m)^([\w-]+|["'][\w-]+["'])[ \t]*:[ \t]*(?:["']([^\r\n]+?)["']|([^\r\n]*?))[ \t]*\r?$`)
	yamlMetadataBlockRegex    = regexp.MustCompile(`(?m)^(?:metadata|"metadata"|'metadata')\s*:\s*$\r?\n((?:[ \t]+\S.*\n?|[ \t]*\r?\n)+)`)
	yamlIndentedKeyValueRegex = regexp.MustCompile(`(?m)^[ \t]+([\w-]+)[ \t]*:[ \t]*(?:["']([^\r\n]+?)["']|([^\r\n]*?))[ \t]*\r?$`)
)

// FilterContext provides contextual information about a discovered file to the
// ScriptFilter and ResourceFilter predicates.
type FilterContext struct {
	// SkillName is the name of the skill as declared in the SKILL.md frontmatter.
	SkillName string

	// RelativeFilePath is the path to the file relative to the skill directory,
	// using forward slashes. For root-level files this is just the filename;
	// for nested files it includes the subdirectory (e.g. "scripts/run.py").
	RelativeFilePath string
}

func newFilterContext(skillName, relativeFilePath string) FilterContext {
	return FilterContext{
		SkillName:        skillName,
		RelativeFilePath: relativeFilePath,
	}
}

// SourceOptions configures file-based skill discovery.
//
// Use this struct to configure discovery without relying on positional
// constructor parameters. Additional options can be added here without
// changing the zero-options NewSource convenience API.
type SourceOptions struct {
	// SearchDepth controls the maximum depth to search for resource and script
	// files within each skill directory. A value of 1 searches only the skill
	// root; a value of 2 also searches one level of subdirectories. When nil,
	// the default depth of 2 is used. Explicit values must be at least 1.
	//
	// SearchDepth applies only to resource and script discovery within a skill
	// directory. It does not affect the discovery of skill directories
	// themselves (those containing a SKILL.md), which is bounded independently.
	// This mirrors the .NET SDK, where the two concerns are configured
	// separately.
	SearchDepth *int

	// ResourceFilter is an optional predicate applied to each candidate resource
	// file after extension filtering. Return true to include the file or false to
	// skip it. When nil, all files matching AllowedResourceExtensions are included.
	ResourceFilter func(FilterContext) bool

	// ScriptFilter is an optional predicate applied to each candidate script file
	// after extension filtering. Return true to include the file or false to skip
	// it. When nil, all files matching AllowedScriptExtensions are included.
	ScriptFilter func(FilterContext) bool

	// AllowedResourceExtensions specifies the allowed file extensions for skill
	// resources.
	//
	// When nil, defaults to ".md", ".json", ".yaml", ".yml", ".csv",
	// ".xml", and ".txt".
	AllowedResourceExtensions []string

	// AllowedScriptExtensions specifies the allowed file extensions for skill
	// scripts.
	//
	// When nil, defaults to ".py", ".js", ".sh", ".ps1", ".cs", and
	// ".csx".
	AllowedScriptExtensions []string

	// ScriptRunner executes discovered file-backed scripts. When nil, scripts are
	// still discovered but return an error if run. Arguments are raw JSON;
	// the default file-script schema describes a positional string array.
	ScriptRunner skills.ScriptRunner

	// Logger is used for discovery diagnostics. When nil, a discard logger is
	// used.
	Logger *slog.Logger
}

// Source discovers file-based skills from one or more filesystems.
//
// A Source applies the normalized directory and extension configuration from
// SourceOptions across all provided filesystems and materializes discovered
// skills as skills.Skill values.
type Source struct {
	filesystems               []fs.FS
	logger                    *slog.Logger
	searchDepth               int
	resourceFilter            func(FilterContext) bool
	scriptFilter              func(FilterContext) bool
	allowedResourceExtensions map[string]bool
	allowedScriptExtensions   map[string]bool
	scriptRunner              skills.ScriptRunner
}

// FSFromSkill returns the root filesystem for a file-backed skill.
func FSFromSkill(skill *skills.Skill) (fs.FS, error) {
	if skill == nil {
		return nil, fmt.Errorf("skill is required")
	}
	if skill.AdditionalProperties == nil {
		return nil, fmt.Errorf("skill %q does not have a backing fs.FS", skill.Frontmatter.Name)
	}
	root, ok := skill.AdditionalProperties[rootFSPropertyKey].(fs.FS)
	if !ok || root == nil {
		return nil, fmt.Errorf("skill %q does not have a backing fs.FS", skill.Frontmatter.Name)
	}
	return root, nil
}

// NewSource creates a file-based skill source with default options.
// It panics if any filesystem is nil.
func NewSource(filesystems ...fs.FS) *Source {
	return NewSourceOptions(SourceOptions{}, filesystems...)
}

// NewSourceOptions creates a file-based skill source using the provided options.
// It panics if any filesystem is nil.
func NewSourceOptions(opts SourceOptions, filesystems ...fs.FS) *Source {
	for index, filesystem := range filesystems {
		if filesystem == nil {
			panic(fmt.Sprintf("fsskills: filesystem at index %d is nil", index))
		}
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	searchDepth := defaultSearchDepth
	if opts.SearchDepth != nil {
		if *opts.SearchDepth < 1 {
			panic(fmt.Sprintf("fsskills: SearchDepth must be at least 1, got %d", *opts.SearchDepth))
		}
		searchDepth = *opts.SearchDepth
	}
	return &Source{
		filesystems:               slices.Clone(filesystems),
		logger:                    logger,
		searchDepth:               searchDepth,
		resourceFilter:            opts.ResourceFilter,
		scriptFilter:              opts.ScriptFilter,
		allowedResourceExtensions: buildExtensionSet(opts.AllowedResourceExtensions, defaultResourceExtensions),
		allowedScriptExtensions:   buildExtensionSet(opts.AllowedScriptExtensions, defaultScriptExtensions),
		scriptRunner:              opts.ScriptRunner,
	}
}

// Skills discovers and loads valid skills from the configured filesystems.
// Each skill retains the instruction text read during discovery.
func (s *Source) Skills(ctx context.Context, sourceContext skills.SourceContext) ([]*skills.Skill, error) {
	telemetry.MarkUsed(telemetry.FeatureFileSkillsSource)
	directories := discoverSkillDirectories(s.filesystems, s.logger)
	s.logger.Info("Discovered potential skills", "count", len(directories))

	skills := make([]*skills.Skill, 0, len(directories))
	for _, directory := range directories {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		skill := s.parseSkillDirectory(directory)
		if skill == nil {
			continue
		}
		skills = append(skills, skill)
		s.logger.Info("Loaded skill", "skillName", skill.Frontmatter.Name)
	}

	s.logger.Info("Successfully loaded skills", "count", len(skills))
	return skills, nil
}

func discoverSkillDirectories(filesystems []fs.FS, logger *slog.Logger) []discoveredSkillDir {
	var results []discoveredSkillDir
	for _, filesystem := range filesystems {
		searchForSkills(filesystem, ".", logger, &results, 0)
	}
	return results
}

// searchForSkills locates skill directories (those containing a SKILL.md).
// This discovery is intentionally bounded by defaultSearchDepth and is
// independent of SourceOptions.SearchDepth, which governs only resource and
// script discovery within an already-discovered skill directory. This matches
// the .NET SDK, which bounds the two concerns separately.
func searchForSkills(filesystem fs.FS, dir string, logger *slog.Logger, results *[]discoveredSkillDir, currentDepth int) {
	entries, err := fs.ReadDir(filesystem, dir)
	if err != nil {
		return
	}

	for _, entry := range entries {
		if entry.Name() != skillFileName {
			continue
		}

		skillPath := path.Join(dir, entry.Name())
		if isUnsafeDirEntry(filesystem, skillPath, entry) {
			logger.Warn("Skipping skill discovery path: symbolic link or inspection failure", "path", skillPath)
			break
		}

		sub := filesystem
		var subErr error
		if dir != "." {
			sub, subErr = fs.Sub(filesystem, dir)
		}
		if subErr == nil {
			*results = append(*results, discoveredSkillDir{rootFS: filesystem, skillFS: sub, path: dir})
		}
		return
	}

	if currentDepth >= defaultSearchDepth {
		return
	}

	for _, entry := range entries {
		entryPath := path.Join(dir, entry.Name())
		if isUnsafeDirEntry(filesystem, entryPath, entry) {
			logger.Warn("Skipping skill discovery path: symbolic link or inspection failure", "path", entryPath)
			continue
		}
		if entry.IsDir() {
			searchForSkills(filesystem, entryPath, logger, results, currentDepth+1)
		}
	}
}

func (s *Source) parseSkillDirectory(directory discoveredSkillDir) *skills.Skill {
	scope := newSkillPathScope(directory.rootFS, directory.path)
	skillFS := directory.skillFS
	logPath := directory.path
	data, err := fs.ReadFile(skillFS, skillFileName)
	if err != nil {
		s.logger.Error("Failed to read SKILL.md", "path", logPath, "error", err)
		return nil
	}
	content := string(data)

	frontmatter, ok := s.tryParseFrontmatter(content, logPath)
	if !ok {
		return nil
	}

	resources := s.discoverResourceFiles(skillFS, scope, frontmatter.Name)
	scripts := s.discoverScriptFiles(skillFS, scope, frontmatter.Name)
	var (
		contentOnce   sync.Once
		cachedContent string
	)
	return &skills.Skill{
		Frontmatter: frontmatter,
		GetContent: func(context.Context) (string, error) {
			contentOnce.Do(func() {
				// Keep the body paired with its parsed metadata; do not reopen a
				// path that may have been replaced since discovery.
				raw := content
				raw += "\n" + buildAvailableResourcesBlock(resources)
				raw += "\n" + buildAvailableScriptsBlock(scripts)
				cachedContent = raw
			})
			return cachedContent, nil
		},
		Resources: resources,
		Scripts:   scripts,
		AdditionalProperties: map[string]any{
			rootFSPropertyKey: skillFS,
		},
	}
}

func (s *Source) tryParseFrontmatter(content, skillFilePath string) (skills.Frontmatter, bool) {
	contentForParsing := strings.TrimPrefix(content, "\uFEFF")
	match := frontmatterRegex.FindStringSubmatchIndex(contentForParsing)
	if match == nil {
		s.logger.Error("SKILL.md does not contain valid YAML frontmatter delimited by '---'", "skillFilePath", skillFilePath)
		return skills.Frontmatter{}, false
	}

	yamlContent := strings.TrimSpace(contentForParsing[match[2]:match[3]])
	frontmatter := skills.Frontmatter{}
	seenFields := make(map[string]struct{}, len(knownFrontmatterFields))

	for _, kv := range yamlKeyValueRegex.FindAllStringSubmatchIndex(yamlContent, -1) {
		key := normalizeFrontmatterKey(yamlContent[kv[2]:kv[3]])
		canonicalKey, recognized := knownFrontmatterFields[strings.ToLower(key)]
		if !recognized {
			continue
		}
		if key != canonicalKey {
			s.logger.Error("SKILL.md uses incorrectly cased frontmatter field", "skillFilePath", skillFilePath, "fieldName", key, "expectedFieldName", canonicalKey)
			return skills.Frontmatter{}, false
		}
		if _, duplicated := seenFields[canonicalKey]; duplicated {
			s.logger.Error("SKILL.md contains duplicate frontmatter field", "skillFilePath", skillFilePath, "fieldName", canonicalKey)
			return skills.Frontmatter{}, false
		}
		seenFields[canonicalKey] = struct{}{}

		value, hasValue := parseYamlValue(yamlContent, kv)
		if !hasValue && canonicalKey != "name" && canonicalKey != "description" {
			continue
		}

		switch canonicalKey {
		case "name":
			frontmatter.Name = value
		case "description":
			frontmatter.Description = value
		case "license":
			frontmatter.License = value
		case "compatibility":
			frontmatter.Compatibility = value
		case "allowed-tools":
			frontmatter.AllowedTools = value
		}
	}

	if metadataMatch := yamlMetadataBlockRegex.FindStringSubmatch(yamlContent); len(metadataMatch) == 2 {
		block := metadataMatch[1]
		metadata := make(map[string]any)
		seenMetadataKeys := make(map[string]struct{})
		for _, kv := range yamlIndentedKeyValueRegex.FindAllStringSubmatchIndex(block, -1) {
			key := block[kv[2]:kv[3]]
			var value string
			if kv[4] >= 0 {
				value = block[kv[4]:kv[5]]
			} else if kv[6] < kv[7] {
				value = block[kv[6]:kv[7]]
			} else {
				value = parseYamlIndentedMetadataValue(block, kv)
			}
			lowerKey := strings.ToLower(key)
			if _, duplicated := seenMetadataKeys[lowerKey]; duplicated {
				s.logger.Warn("SKILL.md contains duplicate metadata key; keeping the first value", "skillFilePath", skillFilePath, "key", key)
				continue
			}
			seenMetadataKeys[lowerKey] = struct{}{}
			metadata[key] = value
		}
		if len(metadata) > 0 {
			frontmatter.Metadata = metadata
		}
	}

	if err := frontmatter.Validate(); err != nil {
		s.logger.Error("SKILL.md has invalid frontmatter", "skillFilePath", skillFilePath, "error", err)
		return skills.Frontmatter{}, false
	}

	if skillFilePath != "." {
		directoryName := path.Base(skillFilePath)
		if frontmatter.Name != directoryName {
			s.logger.Error("SKILL.md name does not match skill directory name", "skillFilePath", skillFilePath, "name", frontmatter.Name, "directoryName", directoryName)
			return skills.Frontmatter{}, false
		}
	}

	return frontmatter, true
}

func normalizeFrontmatterKey(key string) string {
	if len(key) >= 2 && (key[0] == '"' || key[0] == '\'') && key[len(key)-1] == key[0] {
		return key[1 : len(key)-1]
	}
	return key
}

func parseYamlValue(yamlContent string, kv []int) (string, bool) {
	if kv[4] >= 0 {
		return yamlContent[kv[4]:kv[5]], true
	}

	if kv[6] < kv[7] {
		return parseYamlScalarValue(yamlContent, kv), true
	}

	return parseYamlIndentedValue(yamlContent, kv)
}

func parseYamlScalarValue(yamlContent string, kv []int) string {
	value := yamlContent[kv[6]:kv[7]]
	if value == "" {
		return value
	}
	if value[0] != '|' && value[0] != '>' {
		return foldYamlPlainScalarContinuation(value, yamlContent, kv)
	}

	blockLines, ok := collectIndentedBlockLines(yamlContent, kv)
	if !ok {
		return ""
	}

	return foldYamlBlockScalar(value, blockLines)
}

// foldYamlPlainScalarContinuation appends any more-indented lines that follow
// an unquoted inline value. In YAML such lines continue the plain scalar: line
// breaks fold into single spaces and blank lines become newlines. A
// comment-only line is not scalar content; it ends the plain scalar.
func foldYamlPlainScalarContinuation(value, yamlContent string, kv []int) string {
	continuation, ok := collectIndentedBlockLines(yamlContent, kv)
	if !ok {
		return value
	}
	lines := make([]string, 0, len(continuation)+1)
	lines = append(lines, value)
	for _, line := range continuation {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#") {
			break
		}
		lines = append(lines, line)
	}
	return foldYamlLines(lines)
}

func parseYamlIndentedValue(yamlContent string, kv []int) (string, bool) {
	blockLines, ok := collectIndentedBlockLines(yamlContent, kv)
	if !ok {
		return "", false
	}

	if len(blockLines) > 0 {
		if indicator := strings.TrimSpace(blockLines[0]); indicator != "" && (indicator[0] == '|' || indicator[0] == '>') {
			return foldYamlBlockScalar(indicator, blockLines[1:]), true
		}
	}

	value := strings.TrimSpace(strings.Join(normalizeIndentedLines(blockLines), "\n"))
	if value == "" {
		return "", false
	}

	return normalizeFrontmatterKey(value), true
}

func parseYamlIndentedMetadataValue(yamlContent string, kv []int) string {
	lines, _ := collectIndentedBlockLines(yamlContent, kv)
	for _, line := range lines {
		value := strings.TrimSpace(line)
		if value == "" {
			continue
		}
		if len(value) > 2 {
			return normalizeFrontmatterKey(value)
		}
		return value
	}
	return ""
}

// foldYamlBlockScalar folds blockLines according to the YAML block scalar
// indicator (e.g. "|", "|-", "|+", ">", ">-", ">+") given in indicator.
func foldYamlBlockScalar(indicator string, blockLines []string) string {
	for len(blockLines) > 0 && blockLines[0] == "" {
		blockLines = blockLines[1:]
	}
	trailingBlanks := 0
	for len(blockLines) > 0 && blockLines[len(blockLines)-1] == "" {
		trailingBlanks++
		blockLines = blockLines[:len(blockLines)-1]
	}
	scalarStyle := indicator[0]
	keepTrailingNewline := len(indicator) > 1 && indicator[1] == '+'
	normalizedLines := normalizeIndentedLines(blockLines)

	var parsedValue string
	if scalarStyle == '|' {
		parsedValue = strings.Join(normalizedLines, "\n")
	} else {
		parsedValue = foldYamlLines(normalizedLines)
	}

	if keepTrailingNewline {
		return parsedValue + strings.Repeat("\n", trailingBlanks+1)
	}
	return parsedValue
}

func collectIndentedBlockLines(yamlContent string, kv []int) ([]string, bool) {
	lineBreak := strings.IndexByte(yamlContent[kv[1]:], '\n')
	if lineBreak < 0 {
		return nil, false
	}

	remaining := yamlContent[kv[1]+lineBreak+1:]
	if before, ok := strings.CutSuffix(remaining, "\n"); ok {
		remaining = before
	}

	keyIndent := leadingWhitespaceCount(yamlContent[kv[0]:kv[1]])
	var blockLines []string
	for line := range strings.SplitSeq(remaining, "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.TrimSpace(line) == "" {
			blockLines = append(blockLines, "")
			continue
		}
		if leadingWhitespaceCount(line) <= keyIndent {
			break
		}
		blockLines = append(blockLines, line)
	}

	if len(blockLines) == 0 {
		return nil, false
	}

	return blockLines, true
}

func normalizeIndentedLines(blockLines []string) []string {
	commonIndent := -1
	for _, line := range blockLines {
		if line == "" {
			continue
		}
		indent := leadingWhitespaceCount(line)
		if commonIndent < 0 || indent < commonIndent {
			commonIndent = indent
		}
	}
	if commonIndent < 0 {
		commonIndent = 0
	}

	normalizedLines := make([]string, len(blockLines))
	for i, line := range blockLines {
		if line == "" {
			continue
		}
		if commonIndent < len(line) {
			normalizedLines[i] = line[commonIndent:]
		}
	}

	return normalizedLines
}

func foldYamlLines(lines []string) string {
	var builder strings.Builder
	blankLines := 0
	for _, line := range lines {
		if line == "" {
			blankLines++
			continue
		}

		if builder.Len() > 0 {
			if blankLines > 0 {
				builder.WriteString(strings.Repeat("\n", blankLines))
			} else {
				builder.WriteByte(' ')
			}
		}
		builder.WriteString(line)
		blankLines = 0
	}
	return builder.String()
}

func leadingWhitespaceCount(line string) int {
	count := 0
	for count < len(line) && (line[count] == ' ' || line[count] == '\t') {
		count++
	}
	return count
}

func (s *Source) discoverResourceFiles(skillFS fs.FS, scope skillPathScope, skillName string) []skills.Resource {
	seen := make(map[string]bool)
	var resources []skills.Resource
	s.scanForFiles(skillFS, ".", skillName, 1, s.allowedResourceExtensions, s.resourceFilter, "resource", func(filePath string) {
		// Dedup by the exact path (guards against the same file being visited
		// twice), not a case-folded key, which would wrongly collapse two
		// distinct files (e.g. Data.json and data.json) on a case-sensitive
		// filesystem and silently drop one.
		if seen[filePath] {
			return
		}
		seen[filePath] = true
		resources = append(resources, skills.Resource{
			Name: filePath,
			Read: func(context.Context) (any, error) {
				validatedPath, err := scope.validateDiscoveredPathForUse(filePath, "resource")
				if err != nil {
					return nil, err
				}
				data, err := fs.ReadFile(scope.rootFS, validatedPath)
				if err != nil {
					return nil, err
				}
				return string(data), nil
			},
		})
	})
	return resources
}

func (s *Source) discoverScriptFiles(skillFS fs.FS, scope skillPathScope, skillName string) []skills.Script {
	seen := make(map[string]bool)
	var scripts []skills.Script
	s.scanForFiles(skillFS, ".", skillName, 1, s.allowedScriptExtensions, s.scriptFilter, "script", func(filePath string) {
		// Dedup by the exact path (not a case-folded key) so two distinct
		// files differing only in case are both kept on a case-sensitive
		// filesystem. See discoverResourceFiles for details.
		if seen[filePath] {
			return
		}
		seen[filePath] = true
		scripts = append(scripts, newScript(filePath, skillFS, scope, s.scriptRunner))
	})
	return scripts
}

// scanForFiles recursively scans the skill filesystem up to searchDepth levels deep,
// collecting files matching allowedExtensions and the optional predicate filter.
func (s *Source) scanForFiles(
	skillFS fs.FS,
	dir string,
	skillName string,
	currentDepth int,
	allowedExtensions map[string]bool,
	filter func(FilterContext) bool,
	kind string,
	collect func(string),
) {
	if currentDepth > s.searchDepth {
		return
	}

	entries, err := fs.ReadDir(skillFS, dir)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			s.logger.Warn("Failed to read skill directory", "skillName", skillName, "directory", dir, "kind", kind, "error", err)
		}
		return
	}

	for _, entry := range entries {
		entryPath := path.Join(dir, entry.Name())
		if isUnsafeDirEntry(skillFS, entryPath, entry) {
			s.logger.Warn("Skipping file skill path: symbolic link or inspection failure", "skillName", skillName, "filePath", entryPath, "kind", kind)
			continue
		}
		if entry.IsDir() {
			if currentDepth < s.searchDepth {
				s.scanForFiles(skillFS, entryPath, skillName, currentDepth+1, allowedExtensions, filter, kind, collect)
			}
			continue
		}

		// Exclude SKILL.md itself
		if strings.EqualFold(entry.Name(), skillFileName) {
			continue
		}

		ext := strings.ToLower(path.Ext(entry.Name()))
		if ext == "" || !allowedExtensions[ext] {
			if ext == "" {
				s.logger.Debug("Skipping file: extension not in the allowed list", "skillName", skillName, "filePath", entryPath, "extension", "(none)", "kind", kind)
			} else {
				s.logger.Debug("Skipping file: extension not in the allowed list", "skillName", skillName, "filePath", entryPath, "extension", ext, "kind", kind)
			}
			continue
		}

		relativePath := entryPath

		if filter != nil && !filter(newFilterContext(skillName, relativePath)) {
			continue
		}

		collect(relativePath)
	}
}

func isUnsafeDirEntry(filesystem fs.FS, filePath string, entry fs.DirEntry) bool {
	if entry.Type()&fs.ModeSymlink != 0 {
		return true
	}

	readLinkFS, ok := filesystem.(fs.ReadLinkFS)
	if !ok {
		return false
	}

	info, err := readLinkFS.Lstat(filePath)
	if err == nil {
		return info.Mode()&fs.ModeSymlink != 0
	}

	return !errors.Is(err, fs.ErrNotExist)
}

func buildExtensionSet(extensions []string, defaults []string) map[string]bool {
	if extensions == nil {
		extensions = defaults
	}
	validateExtensions(extensions)
	set := make(map[string]bool, len(extensions))
	for _, extension := range extensions {
		set[strings.ToLower(extension)] = true
	}
	return set
}

func validateExtensions(extensions []string) {
	for _, extension := range extensions {
		if extension == "" || extension[0] != '.' {
			panic(fmt.Sprintf("invalid extension %q: must start with '.'", extension))
		}
	}
}

func newScript(name string, fsys fs.FS, scope skillPathScope, runner skills.ScriptRunner) skills.Script {
	additionalProperties := map[string]any{
		"fsskills.scriptFS": fsys,
	}
	return skills.Script{
		Name:                 name,
		ParametersSchema:     defaultFileScriptSchema,
		Run:                  newFileScriptRunFunc(name, scope, runner, additionalProperties),
		AdditionalProperties: additionalProperties,
	}
}

func newFileScriptRunFunc(name string, scope skillPathScope, runner skills.ScriptRunner, additionalProperties map[string]any) func(context.Context, *skills.Skill, json.RawMessage) (any, error) {
	return func(ctx context.Context, owner *skills.Skill, arguments json.RawMessage) (any, error) {
		if err := requireFileSkill(name, owner); err != nil {
			return nil, err
		}
		if runner == nil {
			return nil, fmt.Errorf("script %q cannot be executed because no file script runner was provided", name)
		}
		if _, err := scope.validateDiscoveredPathForUse(name, "script"); err != nil {
			return nil, err
		}
		// Hand the runner a script carrying the same metadata the discovered
		// Script exposes (parameters schema and the backing fs.FS), so runners
		// that inspect them to locate/execute the file see the real values
		// instead of empty ones.
		script := &skills.Script{
			Name:                 name,
			ParametersSchema:     defaultFileScriptSchema,
			AdditionalProperties: additionalProperties,
		}
		return runner(ctx, owner, script, arguments)
	}
}

func requireFileSkill(scriptName string, skill *skills.Skill) error {
	if _, err := FSFromSkill(skill); err != nil {
		return fmt.Errorf("file-based script %q requires a skill with a backing fs.FS: %w", scriptName, err)
	}
	return nil
}

type discoveredSkillDir struct {
	rootFS  fs.FS
	skillFS fs.FS
	path    string
}

func buildAvailableResourcesBlock(resources []skills.Resource) string {
	if len(resources) == 0 {
		return "\n<available_resources />"
	}
	var sb strings.Builder
	sb.WriteString("\n<available_resources>\n")
	for _, resource := range resources {
		if strings.TrimSpace(resource.Description) != "" {
			fmt.Fprintf(&sb, "  <resource name=\"%s\" description=\"%s\"/>\n",
				xmlEscapeAttr(resource.Name), xmlEscapeAttr(resource.Description))
		} else {
			fmt.Fprintf(&sb, "  <resource name=\"%s\"/>\n", xmlEscapeAttr(resource.Name))
		}
	}
	sb.WriteString("</available_resources>")
	return sb.String()
}

func buildAvailableScriptsBlock(scripts []skills.Script) string {
	if len(scripts) == 0 {
		return "\n<available_scripts />"
	}
	var sb strings.Builder
	sb.WriteString("\n<available_scripts>\n")
	for _, script := range scripts {
		namePart := fmt.Sprintf("  <script name=\"%s\"", xmlEscapeAttr(script.Name))
		if strings.TrimSpace(script.Description) != "" {
			namePart += fmt.Sprintf(" description=\"%s\"", xmlEscapeAttr(script.Description))
		}
		if script.ParametersSchema == "" {
			fmt.Fprintf(&sb, "%s/>\n", namePart)
		} else {
			fmt.Fprintf(&sb, "%s>\n", namePart)
			fmt.Fprintf(&sb, "    <parameters_schema>%s</parameters_schema>\n", xmlEscapeContent(script.ParametersSchema))
			sb.WriteString("  </script>\n")
		}
	}
	sb.WriteString("</available_scripts>")
	return sb.String()
}

// xmlEscapeAttr escapes a string for use in an XML attribute value (double-quoted).
func xmlEscapeAttr(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	s = strings.ReplaceAll(s, "\"", "&quot;")
	s = strings.ReplaceAll(s, "'", "&apos;")
	return s
}

// xmlEscapeContent escapes a string for use as XML element content.
// Quotes are intentionally preserved to keep embedded JSON readable.
func xmlEscapeContent(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	s = strings.ReplaceAll(s, ">", "&gt;")
	return s
}
