package imageconfig

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func ptr(s string) *string { return &s }

func spec() *Spec {
	return &Spec{
		Version: SpecVersion,
		Files:   []string{"/etc/app/app.conf"},
		Vars: map[string]Var{
			"PORT":     {Default: ptr("80")},
			"NAME":     {},
			"PASSWORD": {Required: true, Secret: true},
			"MOTD":     {Default: ptr("a\nb"), Multiline: true},
		},
	}
}

func TestRender(t *testing.T) {
	values := Values{"PORT": "8080", "NAME": "web"}
	for _, tc := range []struct{ name, in, want string }{
		{"declared", "listen ${PORT};", "listen 8080;"},
		{"twice", "${NAME}-${NAME}", "web-web"},
		{"undeclared is left", "proxy ${host} $remote ${PORT}", "proxy ${host} $remote 8080"},
		{"escaped", "x $${PORT} y", "x ${PORT} y"},
		{"escaped undeclared is left", "$${other}", "$${other}"},
		{"unterminated", "a ${PORT", "a ${PORT"},
		{"empty name", "${}", "${}"},
		{"value is not rendered again", "${NAME}", "web"},
		{"no template", "plain", "plain"},
		{"adjacent", "${PORT}${NAME}", "8080web"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := Render([]byte(tc.in), values)
			require.NoError(t, err)
			require.Equal(t, tc.want, string(out))
		})
	}
	// A value that looks like a reference is a value.
	out, err := Render([]byte("${A}"), Values{"A": "${B}", "B": "no"})
	require.NoError(t, err)
	require.Equal(t, "${B}", string(out))
}

func TestRender_Bounds(t *testing.T) {
	_, err := Render(make([]byte, MaxTemplateSize+1), nil)
	require.Error(t, err)
	// A small template whose values blow it up is refused too.
	big := strings.Repeat("x", MaxValueLen)
	_, err = Render([]byte(strings.Repeat("${A}", 8)), Values{"A": big})
	require.ErrorContains(t, err, "rendered template is larger")
}

func TestResolve(t *testing.T) {
	s := spec()
	values, env, err := s.Resolve([]string{"PASSWORD=hunter2", "PORT=1", "OTHER=x", "PORT=9090"})
	require.NoError(t, err)
	require.Equal(t, Values{"PORT": "9090", "NAME": "", "PASSWORD": "hunter2", "MOTD": "a\nb"}, values)
	require.Equal(t, []string{"PORT=1", "OTHER=x", "PORT=9090"}, env, "the secret leaves the environment, nothing else does")
	require.NotContains(t, strings.Join(env, ","), "hunter2")
}

func TestResolve_Refusals(t *testing.T) {
	s := spec()
	_, _, err := s.Resolve([]string{"PORT=1"})
	require.EqualError(t, err, "the image requires PASSWORD: set it with -e or --env-file")

	s.Vars["TOKEN"] = Var{Required: true}
	_, _, err = s.Resolve(nil)
	require.EqualError(t, err, "the image requires PASSWORD, TOKEN: set them with -e or --env-file")

	// The errors name the variable and never its value.
	for _, bad := range []string{"line\nbreak", "nul\x00byte", strings.Repeat("v", MaxValueLen+1)} {
		_, _, err = s.Resolve([]string{"PASSWORD=" + bad, "TOKEN=t"})
		require.Error(t, err)
		require.Contains(t, err.Error(), "PASSWORD")
		require.NotContains(t, err.Error(), bad)
	}
	// A multiline variable takes line breaks; the value reaches the
	// rendered files, not the program's environment, which cannot carry
	// one. A value with spaces stays in the environment.
	values, env, err := s.Resolve([]string{"PASSWORD=p", "TOKEN=t", "MOTD=x\ny", "NAME=a b"})
	require.NoError(t, err)
	require.Equal(t, "x\ny", values["MOTD"])
	require.Equal(t, "a b", values["NAME"])
	require.Equal(t, []string{"TOKEN=t", "NAME=a b"}, env)
}

func TestResolve_Pattern(t *testing.T) {
	s := spec()
	s.Vars["PORT"] = Var{Default: ptr("80"), Pattern: `[0-9]{1,5}`}
	s.Vars["PASSWORD"] = Var{Required: true, Secret: true, Pattern: `[^"\\]*`}

	values, _, err := s.Resolve([]string{"PASSWORD=p w'x", "PORT=8080"})
	require.NoError(t, err)
	require.Equal(t, "p w'x", values["PASSWORD"])
	require.Equal(t, "8080", values["PORT"])

	// The pattern matches the whole value, not a part of it, and the error
	// names the variable and the pattern, never the value.
	for name, bad := range map[string]string{
		"PASSWORD": `p w"x`,
		"PORT":     "80; root /",
	} {
		env := []string{"PASSWORD=ok", "PORT=1"}
		env = append(env, name+"="+bad)
		_, _, err := s.Resolve(env)
		require.Error(t, err, name)
		require.Contains(t, err.Error(), name)
		require.Contains(t, err.Error(), "does not match the pattern")
		require.NotContains(t, err.Error(), bad)
	}
	_, _, err = s.Resolve([]string{"PASSWORD=ok", "PORT=x"})
	require.EqualError(t, err, "templates: variable PORT: does not match the pattern the image gives for it, `[0-9]{1,5}`")
	_, _, err = s.Resolve([]string{"PASSWORD=back\\slash"})
	require.ErrorContains(t, err, "PASSWORD")
}

func TestLooksSecret(t *testing.T) {
	for _, tc := range []struct {
		name   string
		secret bool
	}{
		// Credentials.
		{"POSTGRES_PASSWORD", true}, {"REDIS_PASSWORD", true}, {"db_passwd", true}, {"MYSQL_ROOT_PASSWORD", true},
		{"DB_PASS", true}, {"DB_PWD", true}, {"DB_PW", true}, {"PW", true}, {"GPG_PASSPHRASE", true},
		{"API_TOKEN", true}, {"GITHUB_PAT_TOKEN", true}, {"NGROK_AUTHTOKEN", true}, {"ACCESS_TOKENS", true},
		{"AWS_SECRET_ACCESS_KEY", true}, {"CLIENT_SECRET", true}, {"JWT_SECRETS", true},
		{"SSH_KEY", true}, {"KEY", true}, {"ENCRYPTION_KEY", true}, {"AWS_ACCESS_KEY_ID", true}, {"TLS_PRIVATE_KEY", true},
		{"PRIVATEKEY", true}, {"APIKEY", true}, {"STRIPE_APIKEY", true}, {"stripeApiKey", true}, {"APIKey", true},
		{"dbPassword", true}, {"DBPASSWORD", true}, {"api-token", true}, {"auth.token", true},
		{"CREDENTIALS", true}, {"GCP_CREDENTIAL", true}, {"DB_CREDS", true},
		{"BASIC_AUTH", true}, {"AUTH", true}, {"PROXY_AUTH_HEADER", true}, {"HTTP_AUTHORIZATION", true},
		{"AUTH_KEY", true}, {"AUTH_TOKEN", true}, {"PUBLIC_KEY_PASSWORD", true},
		{"MYSECRETVALUE", true}, {"DBPASSWORDHASH", true}, {"TOKENVALUE", true}, {"GITHUBTOKENS", true},
		// Not credentials: the parts are compared whole.
		{"PORT", false}, {"NGINX_PORT", false}, {"PWD", false}, {"OLDPWD", false}, {"PATH", false}, {"HOME", false},
		{"LANG", false}, {"POSTGRES_USER", false}, {"KEYBOARD_LAYOUT", false}, {"MONKEY", false},
		{"AUTH_URL", false}, {"AUTH_MODE", false}, {"AUTHORIZATION_SERVER", false}, {"OAUTH_ISSUER", false},
		{"PUBLIC_KEY", false}, {"SSH_PUBLIC_KEY", false}, {"publicKey", false}, {"PRIVATE_NETWORK", false},
		{"TOKENIZER", false}, {"TOKENIZER_PATH", false}, {"HF_TOKENIZERS", false}, {"SECRETARY", false}, {"PASSWORDLESS", false},
		{"PASSPORT", false}, {"PASSTHROUGH", false}, {"COMPASS", false},
		// Where a credential is, not the credential.
		{"POSTGRES_PASSWORD_FILE", false}, {"SSH_KEY_PATH", false}, {"CREDENTIALS_FILE", false}, {"SECRETS_DIR", false},
		{"", false},
	} {
		require.Equal(t, tc.secret, LooksSecret(tc.name), tc.name)
	}
	require.Equal(t, []string{"A=1", "DB_PASSWORD=****", "B_TOKEN=****", "C"}, MaskEnv([]string{"A=1", "DB_PASSWORD=hunter2", "B_TOKEN=", "C"}))
	require.Nil(t, MaskEnv(nil))
}

// A credential inside a URL is hidden whatever the variable is called; the
// rest of the URL stays readable.
func TestMaskEnvHidesURLPasswords(t *testing.T) {
	require.Equal(t, []string{
		"DATABASE_URL=postgres://app:****@db:5432/app?sslmode=disable",
		"REDIS_URL=redis://:****@cache:6379/0",
		"AMQP=amqp://u:****@h1:5672,amqp://v:****@h2:5672/vh",
		"PLAIN_URL=https://example.com/path?q=a:b@c",
		"USER_ONLY=ssh://git@github.com/x",
		"NOTE=see http://a:****@h and http://h2",
		"DB_PASSWORD=****",
	}, MaskEnv([]string{
		"DATABASE_URL=postgres://app:s3cr3t@db:5432/app?sslmode=disable",
		"REDIS_URL=redis://:pw@cache:6379/0",
		"AMQP=amqp://u:p1@h1:5672,amqp://v:p@2@h2:5672/vh",
		"PLAIN_URL=https://example.com/path?q=a:b@c",
		"USER_ONLY=ssh://git@github.com/x",
		"NOTE=see http://a:b@h and http://h2",
		"DB_PASSWORD=postgres://app:s3cr3t@db",
	}))
	require.Equal(t, "no url", MaskURLPasswords("no url"))
	require.Equal(t, "x://", MaskURLPasswords("x://"))
	require.Equal(t, "a://u:****@", MaskURLPasswords("a://u:p@"))
}

func FuzzMaskURLPasswords(f *testing.F) {
	for _, s := range []string{"postgres://a:b@c/d", "://:@", "x://a:b@c://d:e@f", "a://b@c:d@e", "é://ü:ñ@ß"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		got := MaskURLPasswords(s)
		if !strings.Contains(s, "://") {
			require.Equal(t, s, got)
		}
		require.Equal(t, got, MaskURLPasswords(got), "masking is idempotent")
	})
}

func TestNameParts(t *testing.T) {
	require.Equal(t, []string{"DB", "PASSWORD"}, nameParts("DB_PASSWORD"))
	require.Equal(t, []string{"DB", "PASSWORD"}, nameParts("dbPassword"))
	require.Equal(t, []string{"API", "KEY"}, nameParts("APIKey"))
	require.Equal(t, []string{"STRIPE", "API", "KEY"}, nameParts("stripeApiKey"))
	require.Equal(t, []string{"S3", "BUCKET"}, nameParts("s3-bucket"))
	require.Equal(t, []string{"V2", "TOKEN"}, nameParts("v2Token"))
	require.Empty(t, nameParts("__"))
}

func FuzzLooksSecret(f *testing.F) {
	for _, s := range []string{"DB_PASSWORD", "publicKey", "AUTH_URL", "APIKey", "_", "ñÑaB"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		_ = LooksSecret(name)
		for _, p := range nameParts(name) {
			require.NotEmpty(t, p)
		}
	})
}

func TestDefaults(t *testing.T) {
	s := spec()
	_, ok := s.Defaults()
	require.False(t, ok, "a required variable has no default")
	delete(s.Vars, "PASSWORD")
	values, ok := s.Defaults()
	require.True(t, ok)
	require.Equal(t, Values{"PORT": "80", "NAME": "", "MOTD": "a\nb"}, values)
}

func TestValidate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*Spec)
		msg    string
	}{
		{"version", func(s *Spec) { s.Version = 2 }, "unsupported version"},
		{"no files", func(s *Spec) { s.Files = nil }, "no files"},
		{"relative", func(s *Spec) { s.Files = []string{"etc/x"} }, "clean absolute"},
		{"unclean", func(s *Spec) { s.Files = []string{"/etc/../x"} }, "clean absolute"},
		{"root", func(s *Spec) { s.Files = []string{"/"} }, "clean absolute"},
		{"ours", func(s *Spec) { s.Files = []string{"/.jerboa/config/x"} }, "which Jerboa keeps"},
		{"twice", func(s *Spec) { s.Files = []string{"/a", "/a"} }, "listed twice"},
		{"name", func(s *Spec) { s.Vars["1X"] = Var{} }, "not starting with a digit"},
		{"name chars", func(s *Spec) { s.Vars["A-B"] = Var{} }, "letters, digits"},
		{"required and default", func(s *Spec) { s.Vars["X"] = Var{Required: true, Default: ptr("")} }, "one or the other"},
		{"default with a line break", func(s *Spec) { s.Vars["X"] = Var{Default: ptr("a\nb")} }, "line break"},
		{"pattern", func(s *Spec) { s.Vars["X"] = Var{Pattern: "[a-"} }, "pattern of X"},
		{"pattern only valid once wrapped", func(s *Spec) { s.Vars["X"] = Var{Pattern: "a)|(b"} }, "pattern of X: `a)|(b` does not compile"},
		{"long pattern", func(s *Spec) { s.Vars["X"] = Var{Pattern: strings.Repeat("a", MaxPatternLen+1)} }, "pattern of X"},
		{"default outside the pattern", func(s *Spec) { s.Vars["X"] = Var{Default: ptr("80x"), Pattern: "[0-9]+"} }, "does not match"},
		{"description", func(s *Spec) { s.Vars["X"] = Var{Description: strings.Repeat("d", MaxDescriptionLen+1)} }, "description"},
		{"too many files", func(s *Spec) {
			s.Files = nil
			for i := range MaxFiles + 1 {
				s.Files = append(s.Files, "/f"+strings.Repeat("x", i))
			}
		}, "more than"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := spec()
			tc.change(s)
			require.ErrorContains(t, s.Validate(), tc.msg)
		})
	}
	require.NoError(t, spec().Validate())
}

func TestParse(t *testing.T) {
	s := spec()
	s.Files = []string{"/b", "/a"}
	data, err := s.Marshal()
	require.NoError(t, err)
	again, err := s.Marshal()
	require.NoError(t, err)
	require.Equal(t, data, again, "the encoding is canonical")
	got, err := Parse(data)
	require.NoError(t, err)
	require.Equal(t, []string{"/a", "/b"}, got.Files)
	require.Equal(t, s.Vars, got.Vars)

	_, err = Parse([]byte("{"))
	require.Error(t, err)
	_, err = Parse(make([]byte, MaxSpecSize+1))
	require.ErrorContains(t, err, "larger than")
	_, err = Parse([]byte(`{"version":1,"files":["../x"]}`))
	require.Error(t, err)
}

// stageTree writes files (guest path to content) under a new directory.
func stageTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for g, content := range files {
		p := hostPath(root, g)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o640))
	}
	return root
}

func TestStage(t *testing.T) {
	s := &Spec{Version: SpecVersion, Files: []string{"/etc/app/app.conf"}, Vars: map[string]Var{
		"PORT":   {Default: ptr("80")},
		"UNUSED": {Default: ptr("u")},
	}}
	root := stageTree(t, map[string]string{"/etc/app/app.conf": "port ${PORT}\n", "/etc/app/other": "kept"})
	warnings, err := Stage(root, s)
	require.NoError(t, err)
	require.Equal(t, []string{"templates: no template uses ${UNUSED}"}, warnings)

	link, err := os.Readlink(hostPath(root, "/etc/app/app.conf"))
	require.NoError(t, err)
	require.Equal(t, "/.jerboa/config/etc/app/app.conf", link)
	src, err := os.ReadFile(hostPath(root, "/.jerboa/templates/etc/app/app.conf"))
	require.NoError(t, err)
	require.Equal(t, "port ${PORT}\n", string(src))
	rendered := hostPath(root, "/.jerboa/config/etc/app/app.conf")
	out, err := os.ReadFile(rendered)
	require.NoError(t, err)
	require.Equal(t, "port 80\n", string(out), "the image runs with the defaults as it is")
	info, err := os.Stat(rendered)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0o640), info.Mode().Perm(), "the file keeps its mode")
	other, err := os.ReadFile(hostPath(root, "/etc/app/other"))
	require.NoError(t, err)
	require.Equal(t, "kept", string(other))

	data, err := os.ReadFile(hostPath(root, SpecPath))
	require.NoError(t, err)
	got, err := Parse(data)
	require.NoError(t, err)
	require.Equal(t, s.Files, got.Files)
}

// The link a template becomes is read by the guest, which knows only /:
// its target must keep the guest's separators on every host, Windows
// included, as burrow copies it into the image byte for byte.
func TestStage_LinkTargetIsAGuestPath(t *testing.T) {
	s := &Spec{Version: SpecVersion, Files: []string{"/etc/fsprobe/app.conf", "/srv/a/b/c.ini"}}
	root := stageTree(t, map[string]string{"/etc/fsprobe/app.conf": "x", "/srv/a/b/c.ini": "y"})
	_, err := Stage(root, s)
	require.NoError(t, err)
	for _, f := range s.Files {
		info, err := os.Lstat(hostPath(root, f))
		require.NoError(t, err)
		require.NotZero(t, info.Mode()&os.ModeSymlink, "%s is a link", f)
		link, err := os.Readlink(hostPath(root, f))
		require.NoError(t, err)
		require.Equal(t, ConfigDir+f, link, "%s links to its rendered file by its guest path", f)
		require.NotContains(t, link, `\`)
	}
}

func TestStage_Required(t *testing.T) {
	s := &Spec{Version: SpecVersion, Files: []string{"/a"}, Vars: map[string]Var{"P": {Required: true}}}
	root := stageTree(t, map[string]string{"/a": "${P}"})
	_, err := Stage(root, s)
	require.NoError(t, err)
	_, err = os.Stat(hostPath(root, ConfigDir+"/a"))
	require.True(t, os.IsNotExist(err), "nothing to render without the required value")
}

func TestStage_Refusals(t *testing.T) {
	s := &Spec{Version: SpecVersion, Files: []string{"/a"}}
	_, err := Stage(stageTree(t, nil), s)
	require.ErrorContains(t, err, "/a is not in the image")

	root := stageTree(t, map[string]string{"/a": "x", "/.jerboa/mine": "y"})
	_, err = Stage(root, s)
	require.ErrorContains(t, err, "has /.jerboa already")

	root = stageTree(t, map[string]string{"/target": "x"})
	require.NoError(t, os.Symlink("/target", hostPath(root, "/a")))
	_, err = Stage(root, s)
	require.ErrorContains(t, err, "not a regular file")

	root = stageTree(t, map[string]string{"/a": strings.Repeat("x", MaxTemplateSize+1)})
	_, err = Stage(root, s)
	require.ErrorContains(t, err, "larger than")
}

// readTree is a ReadFunc of a staged tree.
func readTree(root string) ReadFunc {
	return func(_ context.Context, p string, max int64) ([]byte, error) {
		data, err := os.ReadFile(hostPath(root, p))
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		if int64(len(data)) > max {
			return nil, os.ErrInvalid
		}
		return data, err
	}
}

func TestLoadAndWriteTree(t *testing.T) {
	img, err := Load(context.Background(), readTree(t.TempDir()))
	require.NoError(t, err)
	require.Nil(t, img, "an image without templates has none")

	s := spec()
	root := stageTree(t, map[string]string{"/etc/app/app.conf": "port=${PORT} password=${PASSWORD} motd=${MOTD}"})
	_, err = Stage(root, s)
	require.NoError(t, err)
	img, err = Load(context.Background(), readTree(root))
	require.NoError(t, err)
	require.NotNil(t, img)
	values, _, err := img.Spec.Resolve([]string{"PASSWORD=pw", "PORT=1"})
	require.NoError(t, err)
	out := filepath.Join(t.TempDir(), "tree")
	n, err := img.WriteTree(out, values, nil)
	require.NoError(t, err)
	data, err := os.ReadFile(filepath.Join(out, "etc", "app", "app.conf"))
	require.NoError(t, err)
	require.Equal(t, "port=1 password=pw motd=a\nb", string(data))
	require.Equal(t, int64(len(data)), n)

	// A template missing from the image is an error, not an empty file.
	require.NoError(t, os.Remove(hostPath(root, TemplatesDir+"/etc/app/app.conf")))
	_, err = Load(context.Background(), readTree(root))
	require.ErrorContains(t, err, "read the source of /etc/app/app.conf")
}

// An image whose spec is only [init] renders a tree all the same: empty
// for PostgreSQL, the statements file for MySQL.
func TestWriteTree_Init(t *testing.T) {
	for _, engine := range []string{EnginePostgres, EngineMySQL} {
		img := &Image{Spec: &Spec{Version: SpecVersion, Init: &Init{Engine: engine, Data: "/d", Port: 1, User: "u", Database: "d"}}}
		out := filepath.Join(t.TempDir(), "tree")
		n, err := img.WriteTree(out, nil, []byte("SELECT 1;"))
		require.NoError(t, err)
		entries, err := os.ReadDir(out)
		require.NoError(t, err)
		if engine == EnginePostgres {
			require.Empty(t, entries)
			require.Zero(t, n)
			continue
		}
		data, err := os.ReadFile(filepath.Join(out, ".init.sql"))
		require.NoError(t, err)
		require.Equal(t, "SELECT 1;", string(data))
		info, err := os.Stat(filepath.Join(out, ".init.sql"))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0o600), info.Mode().Perm())
	}
}

func TestRefs(t *testing.T) {
	require.Equal(t, []string{"A", "B"}, Refs([]byte("${A} ${B} ${A} $${C} ${not-a-name} ${")))
}

func FuzzParse(f *testing.F) {
	data, _ := spec().Marshal()
	f.Add(data)
	f.Add([]byte(`{"version":1,"files":["/a"],"vars":{"X":{"required":true}}}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		s, err := Parse(data)
		if err != nil {
			return
		}
		// What parses is valid, and encodes to what parses the same.
		require.NoError(t, s.Validate())
		again, err := s.Marshal()
		require.NoError(t, err)
		s2, err := Parse(again)
		require.NoError(t, err)
		require.Equal(t, s.Files, s2.Files)
	})
}

func FuzzRender(f *testing.F) {
	f.Add([]byte("listen ${PORT}; $${PORT} ${other} ${"), "8080")
	f.Fuzz(func(t *testing.T, src []byte, value string) {
		out, err := Render(src, Values{"PORT": value})
		if err != nil {
			return
		}
		require.LessOrEqual(t, len(out), MaxTemplateSize)
		// A template that names no variable of ours renders as it is.
		if !strings.Contains(string(src), "${PORT}") {
			require.Equal(t, string(src), string(out))
		}
	})
}

// A pattern that does not compile is quoted as the author wrote it, not as
// the anchored expression it is compiled into.
func TestPatternCompileErrorQuotesTheAuthorsPattern(t *testing.T) {
	_, err := compilePattern("[0-9")
	require.EqualError(t, err, "`[0-9` does not compile: missing closing ] in `[0-9`")
	require.NotContains(t, err.Error(), "(?:")
	require.NotContains(t, err.Error(), ")$")
	_, err = compilePattern("a)|(b")
	require.ErrorContains(t, err, "`a)|(b` does not compile: unexpected )")
	re, err := compilePattern("a|b")
	require.NoError(t, err)
	require.False(t, re.MatchString("ab"), "still anchored")
}
