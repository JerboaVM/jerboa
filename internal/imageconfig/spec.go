// Package imageconfig is how an image is configured from the environment
// of a run: the image names configuration files that are templates and the
// variables they take, and each run renders them with the values given to
// `jerboa run -e` / `--env-file` before the VM starts.
//
// A program that never reads its environment (nginx, haproxy, redis,
// prometheus) is configured this way all the same: what it reads is a file,
// and the file is rendered.
//
// Where the files are. At build time each template file F of the image is
// moved to TemplatesDir/F (its source) and F becomes a symbolic link to
// ConfigDir/F. The image itself holds ConfigDir/F rendered with the
// defaults, so it runs as it is, with an older Jerboa or none. At run time
// the daemon renders the templates again, with the run's values, into a
// small Burrow volume of the VM's own, mounted read-only on ConfigDir: the
// links now lead to the run's files, and nothing else of the image changes.
// SpecPath, in the image, says which files are templates and which
// variables there are: everything is inside the disk, under its digest.
package imageconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"regexp"
	"regexp/syntax"
	"slices"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Where an image keeps what this package reads and writes. Guest paths.
const (
	// Dir holds everything below.
	Dir = "/.jerboa"
	// SpecPath is the Spec of the image, as JSON.
	SpecPath = Dir + "/templates.json"
	// TemplatesDir holds the source of each template at its own path.
	TemplatesDir = Dir + "/templates"
	// ConfigDir holds each template rendered, at its own path. A run mounts
	// its own rendering here.
	ConfigDir = Dir + "/config"
)

// SpecVersion is the version of the Spec format this package reads and
// writes.
const SpecVersion = 1

// Bounds of a Spec and of what it renders. A Spec comes from an image, which
// may come from a registry: everything is bounded before it is used.
const (
	MaxFiles          = 64
	MaxVars           = 128
	MaxNameLen        = 64
	MaxDescriptionLen = 512
	MaxPatternLen     = 1024
	// MaxValueLen bounds a variable's value, default or given.
	MaxValueLen = 64 << 10
	// MaxTemplateSize bounds one template, as source and as rendered.
	MaxTemplateSize = 256 << 10
	// MaxRenderedSize bounds everything one run renders.
	MaxRenderedSize = 4 << 20
	// MaxSpecSize bounds the JSON of a Spec.
	MaxSpecSize = 256 << 10
)

// Var is a variable the templates of an image take.
type Var struct {
	// Default is the value when a run gives none. Nil with Required false
	// is the empty string.
	Default *string `json:"default,omitempty"`
	// Required refuses a run that gives no value. It has no default.
	Required bool `json:"required,omitempty"`
	// Secret keeps the value out of everything Jerboa shows or keeps: the
	// VM's environment and record, inspect, logs and errors. It reaches the
	// program only through the rendered files.
	Secret bool `json:"secret,omitempty"`
	// Multiline lets the value hold line breaks. Off, a value with one is
	// refused: a line break in a configuration file is a new directive.
	Multiline bool `json:"multiline,omitempty"`
	// Pattern, when set, is a regular expression (RE2 syntax) the whole
	// value must match, the default included: what a configuration file
	// can take where the variable goes, since a template inserts the
	// value as it is.
	Pattern string `json:"pattern,omitempty"`
	// Description says what the variable is for, for inspect and the docs.
	Description string `json:"description,omitempty"`
}

// Spec is which files of an image are templates and which variables they
// take.
type Spec struct {
	Version int `json:"version"`
	// Files are the guest paths of the templates, absolute and clean,
	// sorted.
	Files []string `json:"files"`
	// Vars are the variables, by name.
	Vars map[string]Var `json:"vars,omitempty"`
	// Init is how the image's database is initialized from its variables
	// the first time a volume holds its data; nil for an image without.
	Init *Init `json:"init,omitempty"`
}

// The database engines whose initialization Jerboa knows, as the official
// Docker images' entry points do.
const (
	EnginePostgres = "postgres"
	EngineMySQL    = "mysql"
)

// InitSQLFile is, under ConfigDir, the file of SQL statements a MySQL image
// runs at start (its init_file): empty except on the first start of its
// data volume.
const InitSQLFile = "/.init.sql"

// Init says how the database of an image is initialized.
type Init struct {
	// Engine is EnginePostgres or EngineMySQL.
	Engine string `json:"engine"`
	// Data is where the data directory's volume is mounted.
	Data string `json:"data"`
	// Port is the port the server listens on, in the guest.
	Port int `json:"port"`
	// User, Password and Database are the account the image's data
	// directory was made with, which initialization logs in as
	// (PostgreSQL). They are the package's published defaults, not
	// secrets.
	User     string `json:"user,omitempty"`
	Password string `json:"password,omitempty"`
	Database string `json:"database,omitempty"`
}

// Validate checks i names an engine Jerboa knows, a clean data path and a
// port.
func (i *Init) Validate() error {
	switch i.Engine {
	case EnginePostgres, EngineMySQL:
	default:
		return fmt.Errorf("init: unknown engine %q: postgres or mysql", i.Engine)
	}
	if !strings.HasPrefix(i.Data, "/") || path.Clean(i.Data) != i.Data || i.Data == "/" {
		return fmt.Errorf("init: data %q is not a clean absolute path of a directory", i.Data)
	}
	if i.Data == Dir || strings.HasPrefix(i.Data, Dir+"/") {
		return fmt.Errorf("init: data %s is under %s, which Jerboa keeps", i.Data, Dir)
	}
	if i.Port < 1 || i.Port > 65535 {
		return fmt.Errorf("init: port %d is not 1 to 65535", i.Port)
	}
	for _, f := range []string{i.User, i.Password, i.Database} {
		if len(f) > MaxNameLen || strings.ContainsAny(f, "\x00\r\n") {
			return fmt.Errorf("init: user, password and database are at most %d bytes, on one line", MaxNameLen)
		}
	}
	if i.Engine == EnginePostgres && (i.User == "" || i.Database == "") {
		return fmt.Errorf("init: a postgres image names the account its data directory was made with (user, password, database)")
	}
	return nil
}

// Validate checks s is a Spec this package can render: bounded, with clean
// paths outside Dir and variable names of the environment.
func (s *Spec) Validate() error {
	if s.Version != SpecVersion {
		return fmt.Errorf("templates: unsupported version %d", s.Version)
	}
	if len(s.Files) == 0 && s.Init == nil {
		return fmt.Errorf("templates: no files")
	}
	if s.Init != nil {
		if err := s.Init.Validate(); err != nil {
			return err
		}
	}
	if len(s.Files) > MaxFiles {
		return fmt.Errorf("templates: %d files, more than %d", len(s.Files), MaxFiles)
	}
	if len(s.Vars) > MaxVars {
		return fmt.Errorf("templates: %d variables, more than %d", len(s.Vars), MaxVars)
	}
	seen := map[string]bool{}
	for _, f := range s.Files {
		if err := ValidateFile(f); err != nil {
			return err
		}
		if seen[f] {
			return fmt.Errorf("templates: %s is listed twice", f)
		}
		if f == InitSQLFile {
			return fmt.Errorf("templates: %s is Jerboa's", f)
		}
		seen[f] = true
	}
	for name, v := range s.Vars {
		if err := ValidateName(name); err != nil {
			return err
		}
		if v.Required && v.Default != nil {
			return fmt.Errorf("templates: variable %s is required and has a default: it is one or the other", name)
		}
		if v.Pattern != "" {
			if len(v.Pattern) > MaxPatternLen {
				return fmt.Errorf("templates: pattern of %s is longer than %d bytes", name, MaxPatternLen)
			}
			if _, err := compilePattern(v.Pattern); err != nil {
				return fmt.Errorf("templates: pattern of %s: %w", name, err)
			}
		}
		if v.Default != nil {
			if err := checkValue(name, *v.Default, v); err != nil {
				return fmt.Errorf("templates: default of %w", err)
			}
		}
		if len(v.Description) > MaxDescriptionLen {
			return fmt.Errorf("templates: description of %s is longer than %d bytes", name, MaxDescriptionLen)
		}
	}
	return nil
}

// ValidateFile checks f is a path a template may have: absolute, clean, not
// the root and not under Dir.
func ValidateFile(f string) error {
	if !strings.HasPrefix(f, "/") || path.Clean(f) != f || f == "/" {
		return fmt.Errorf("templates: %q is not a clean absolute path of a file", f)
	}
	if f == Dir || strings.HasPrefix(f, Dir+"/") {
		return fmt.Errorf("templates: %s is under %s, which Jerboa keeps", f, Dir)
	}
	if len(f) > 1024 {
		return fmt.Errorf("templates: path %.64q... is longer than 1024 bytes", f)
	}
	return nil
}

// ValidateName checks name is a variable name as a shell writes one:
// letters, digits and underscores, not starting with a digit.
func ValidateName(name string) error {
	if name == "" || len(name) > MaxNameLen {
		return fmt.Errorf("templates: variable name %q: 1 to %d characters", name, MaxNameLen)
	}
	for i, c := range name {
		switch {
		case c == '_', c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z':
		case c >= '0' && c <= '9' && i > 0:
		default:
			return fmt.Errorf("templates: variable name %q: letters, digits and _, not starting with a digit", name)
		}
	}
	return nil
}

// compilePattern compiles a variable's pattern, anchored: it matches the
// whole value. RE2 runs in time linear in the value, whatever the pattern,
// which comes from an image.
//
// The pattern is first compiled as the author wrote it, so that an error
// quotes their pattern, not the anchored one; and so that a pattern which is
// only valid once wrapped ("a)|(b") is refused rather than read as another.
func compilePattern(p string) (*regexp.Regexp, error) {
	if _, err := regexp.Compile(p); err != nil {
		var syn *syntax.Error
		if errors.As(err, &syn) {
			return nil, fmt.Errorf("%s does not compile: %s in %s", quotePattern(p), syn.Code, quotePattern(syn.Expr))
		}
		return nil, fmt.Errorf("%s does not compile: %w", quotePattern(p), err)
	}
	re, err := regexp.Compile(`^(?:` + p + `)$`)
	if err != nil {
		return nil, fmt.Errorf("%s does not compile: %w", quotePattern(p), err)
	}
	return re, nil
}

// quotePattern writes p between backquotes, as it is, when it can: a
// pattern is full of quotes and backslashes that %q would double.
func quotePattern(p string) string {
	if strconv.CanBackquote(p) {
		return "`" + p + "`"
	}
	return strconv.Quote(p)
}

// checkValue refuses a value the templates cannot take. The error names the
// variable and, for a pattern, the pattern, never the value: it may be a
// secret.
func checkValue(name, value string, v Var) error {
	multiline := v.Multiline
	if len(value) > MaxValueLen {
		return fmt.Errorf("%s: longer than %d bytes", name, MaxValueLen)
	}
	if strings.IndexByte(value, 0) >= 0 {
		return fmt.Errorf("%s: holds a NUL byte", name)
	}
	if !multiline && strings.ContainsAny(value, "\r\n") {
		return fmt.Errorf("%s: holds a line break, which the image does not allow for it", name)
	}
	if v.Pattern != "" {
		re, err := compilePattern(v.Pattern)
		if err != nil {
			return fmt.Errorf("%s: pattern: %w", name, err)
		}
		if !re.MatchString(value) {
			return fmt.Errorf("%s: does not match the pattern the image gives for it, %s", name, quotePattern(v.Pattern))
		}
	}
	return nil
}

// Parse decodes and validates a Spec read from an image. Files come back
// sorted.
func Parse(data []byte) (*Spec, error) {
	if len(data) > MaxSpecSize {
		return nil, fmt.Errorf("templates: %s is larger than %d bytes", SpecPath, MaxSpecSize)
	}
	var s Spec
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("templates: parse %s: %w", SpecPath, err)
	}
	if err := s.Validate(); err != nil {
		return nil, err
	}
	sort.Strings(s.Files)
	return &s, nil
}

// Marshal is the canonical encoding of s: what an image holds at SpecPath,
// the same bytes for the same Spec.
func (s *Spec) Marshal() ([]byte, error) {
	c := *s
	c.Files = append([]string(nil), s.Files...)
	sort.Strings(c.Files)
	// encoding/json writes map keys sorted.
	data, err := json.Marshal(c)
	if err != nil {
		return nil, fmt.Errorf("templates: encode: %w", err)
	}
	return data, nil
}

// Names returns the variable names, sorted.
func (s *Spec) Names() []string {
	names := make([]string, 0, len(s.Vars))
	for n := range s.Vars {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// HasRequired reports whether a variable has no value unless a run gives
// one: the image cannot render its templates by itself.
func (s *Spec) HasRequired() bool {
	for _, v := range s.Vars {
		if v.Required {
			return true
		}
	}
	return false
}

// SecretNames returns the names of the secret variables, sorted.
func (s *Spec) SecretNames() []string {
	var names []string
	for _, n := range s.Names() {
		if s.Vars[n].Secret {
			names = append(names, n)
		}
	}
	return names
}

// secretSuffixes are the words that make a part of a variable's name say its
// value is a credential: the part is the word (DB_PASSWORD, API_TOKEN) or
// ends with it (DBPASSWORD, NGROK_AUTHTOKEN, stripeApiKey's APIKEY). Only
// the end of a part counts, so TOKENIZER, SECRETARY and PASSWORDLESS do not.
var secretSuffixes = []string{
	"PASSWORD", "PASSWORDS", "PASSWD", "PASSPHRASE",
	"SECRET", "SECRETS", "TOKEN", "TOKENS",
	"CREDENTIAL", "CREDENTIALS", "CREDS",
	"APIKEY", "APIKEYS", "PRIVATEKEY", "SECRETKEY", "ACCESSKEY", "AUTHKEY",
}

// secretInfixes say a credential anywhere inside a part, as words run
// together, except in notSecretWords.
var secretInfixes = []string{"PASSWORD", "PASSWD", "PASSPHRASE", "SECRET", "TOKEN", "CREDENTIAL", "APIKEY", "PRIVATEKEY"}

// notSecretWords are ordinary words that contain a secretInfix.
var notSecretWords = []string{
	"TOKENIZER", "TOKENIZERS", "TOKENIZE", "TOKENIZED", "TOKENIZATION", "DETOKENIZER",
	"SECRETARY", "SECRETARIES", "SECRETARIAT", "PASSWORDLESS",
}

// secretParts are short words that say a credential only as a whole part:
// DB_PASS, DB_PWD, DB_PW, SSH_KEY. KEY is a credential unless PUBLIC comes
// before it (PUBLIC_KEY, publicKey).
var secretParts = []string{"PASS", "PWD", "PW", "KEY", "KEYS"}

// authParts name the credential itself (BASIC_AUTH, HTTP_AUTHORIZATION,
// AUTH_HEADER) when last or followed by an authDetails word, and a setting
// about it otherwise (AUTH_URL, AUTH_MODE, AUTHORIZATION_SERVER).
var authParts = []string{"AUTH", "AUTHORIZATION"}
var authDetails = []string{"HEADER", "VALUE", "STRING", "DATA", "BASIC", "BEARER"}

// pathParts end the name of a variable that holds where a credential is, not
// the credential: PASSWORD_FILE (Docker's convention), SSH_KEY_PATH.
var pathParts = []string{"FILE", "PATH", "DIR"}

// LooksSecret reports whether a variable's name says its value is a
// credential (DB_PASSWORD, API_TOKEN, AWS_SECRET_ACCESS_KEY, SSH_KEY,
// stripeApiKey...), whether or not an image declares it secret: what Jerboa
// shows of a run's environment hides its value. The name is split into parts
// at '_', '-', '.' and camelCase boundaries and the parts are compared whole,
// not searched for: AUTH_URL, PUBLIC_KEY and PRIVATE_NETWORK are not
// credentials. A part with a credential word run into others
// (MYSECRETVALUE) is hidden unless it is an ordinary word (TOKENIZER,
// SECRETARY, PASSWORDLESS). A doubtful name (KEY, PW, ACCESS_KEY_ID) is
// hidden.
func LooksSecret(name string) bool {
	parts := nameParts(name)
	if len(parts) == 0 {
		return false
	}
	// PWD and OLDPWD alone are the shell's working directories.
	if len(parts) == 1 && (parts[0] == "PWD" || parts[0] == "OLDPWD") {
		return false
	}
	if len(parts) > 1 && slices.Contains(pathParts, parts[len(parts)-1]) {
		return false
	}
	for i, p := range parts {
		for _, w := range secretSuffixes {
			if strings.HasSuffix(p, w) {
				return true
			}
		}
		// Words run together (MYSECRETVALUE, DBPASSWORDHASH) are hidden
		// too, unless the word is a known one that only contains a
		// credential word.
		if !slices.Contains(notSecretWords, p) {
			for _, w := range secretInfixes {
				if strings.Contains(p, w) {
					return true
				}
			}
		}
		if slices.Contains(secretParts, p) {
			if (p == "KEY" || p == "KEYS") && i > 0 && parts[i-1] == "PUBLIC" {
				continue
			}
			return true
		}
		if slices.Contains(authParts, p) && (i == len(parts)-1 || slices.Contains(authDetails, parts[i+1])) {
			return true
		}
	}
	return false
}

// nameParts splits a variable's name into upper-case parts at '_', '-', '.'
// and camelCase boundaries: "dbPassword" and "DB_PASSWORD" are both DB and
// PASSWORD, "APIKey" is API and KEY.
func nameParts(name string) []string {
	var parts []string
	var cur []rune
	flush := func() {
		if len(cur) > 0 {
			parts = append(parts, strings.ToUpper(string(cur)))
			cur = cur[:0]
		}
	}
	rs := []rune(name)
	for i, r := range rs {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			flush()
			continue
		}
		if i > 0 && unicode.IsUpper(r) && len(cur) > 0 {
			prev := rs[i-1]
			nextLower := i+1 < len(rs) && unicode.IsLower(rs[i+1])
			if unicode.IsLower(prev) || unicode.IsDigit(prev) || (unicode.IsUpper(prev) && nextLower) {
				flush()
			}
		}
		cur = append(cur, r)
	}
	flush()
	return parts
}

// MaskedValue is what Jerboa shows in place of a hidden value.
const MaskedValue = "****"

// MaskEnv returns env (KEY=VALUE) with the value of every variable whose
// name LooksSecret replaced by MaskedValue, and, in any other value, the
// password of every URL that carries one (MaskURLPasswords): DATABASE_URL
// and the like hold their credential inside the value, under a name that
// does not say so.
func MaskEnv(env []string) []string {
	if env == nil {
		return nil
	}
	out := make([]string, len(env))
	for i, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		switch {
		case ok && LooksSecret(k):
			kv = k + "=" + MaskedValue
		case ok:
			kv = k + "=" + MaskURLPasswords(v)
		}
		out[i] = kv
	}
	return out
}

// MaskURLPasswords replaces with MaskedValue the password of every URL in s
// written scheme://user:password@host: the user and the rest of the URL stay,
// so the value still says where it points. A value may hold several URLs
// (a list of hosts); each is masked. The userinfo ends at the last "@"
// before the end of the authority ("/", "?", "#", "," or a blank), so a
// password with an "@" in it is masked whole. A password with one of those
// characters unencoded is not recognized: this is a safety net for what
// inspect shows, not a guarantee.
func MaskURLPasswords(s string) string {
	if !strings.Contains(s, "://") {
		return s
	}
	var b strings.Builder
	rest := s
	for {
		i := strings.Index(rest, "://")
		if i < 0 {
			b.WriteString(rest)
			return b.String()
		}
		start := i + len("://")
		b.WriteString(rest[:start])
		rest = rest[start:]
		end := strings.IndexFunc(rest, func(r rune) bool {
			return r == '/' || r == '?' || r == '#' || r == ',' || unicode.IsSpace(r)
		})
		if end < 0 {
			end = len(rest)
		}
		authority := rest[:end]
		if at := strings.LastIndexByte(authority, '@'); at >= 0 {
			if user, _, hasPassword := strings.Cut(authority[:at], ":"); hasPassword {
				b.WriteString(user + ":" + MaskedValue)
				b.WriteString(authority[at:])
				rest = rest[end:]
				continue
			}
		}
		b.WriteString(authority)
		rest = rest[end:]
	}
}
