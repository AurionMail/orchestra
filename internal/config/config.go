package config

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Config represents the parsed central environment configuration.
type Config struct {
	Domain            string
	DataDir           string
	Port              string // Orchestrator proxy port (defaults to 8090)
	Host              string // Orchestrator proxy host (defaults to 127.0.0.1)
	SessionTime       string // TTL for authentication sessions (defaults to 24h)
	SecretBulwarkSSO  string // Secret for BulwarkMail SSO integration
	SecretCryptpadSSO string // Secret for CryptPad SSO integration
	SecretCapitolSSO  string // Secret for Capitol Admin SSO integration

	// Raw key-value store loaded from .env
	Raw map[string]string
}

// Load reads and parses a .env file from the given path.
func Load(envPath string) (*Config, error) {
	file, err := os.Open(envPath)
	if err != nil {
		return nil, fmt.Errorf("failed to open configuration file %s: %w", envPath, err)
	}
	defer file.Close()

	raw := make(map[string]string)
	scanner := bufio.NewScanner(file)

	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())

		// Skip empty lines and comments
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}

		// Split by first '='
		parts := strings.SplitN(line, "=", 2)
		if len(parts) != 2 {
			continue
		}

		key := strings.TrimSpace(parts[0])
		val := strings.TrimSpace(parts[1])
		val = strings.Trim(val, `"'`)
		raw[key] = val
	}

	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("error reading configuration file: %w", err)
	}

	cfg := &Config{
		Domain:            raw["DOMAIN"],
		DataDir:           raw["DATA_DIR"],
		Port:              raw["ORCHESTRATOR_PORT"],
		Host:              raw["ORCHESTRATOR_HOST"],
		SessionTime:       raw["SESSION_TIME"],
		SecretBulwarkSSO:  raw["WEBMAIL_OAUTH_CLIENT_SECRET"],
		SecretCryptpadSSO: raw["CRYPTPAD_OAUTH_CLIENT_SECRET"],
		SecretCapitolSSO:  raw["CAPITOL_OAUTH_CLIENT_SECRET"],
		Raw:               raw,
	}

	if cfg.Port == "" {
		cfg.Port = "8090"
	}
	if cfg.Host == "" {
		cfg.Host = "127.0.0.1"
	}
	if cfg.DataDir == "" {
		cfg.DataDir = "./data"
	}
	if cfg.SessionTime == "" {
		cfg.SessionTime = "744" // 31 days in hours
	}

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	return cfg, nil
}

func (c *Config) Validate() error {
	if c.Domain == "" {
		return fmt.Errorf("missing mandatory configuration: DOMAIN")
	}
	if c.DataDir == "" {
		return fmt.Errorf("missing mandatory configuration: DATA_DIR")
	}
	return nil
}

// -----------------------------------------------------------------------------
// HYDRA CONFIG GENERATOR
// -----------------------------------------------------------------------------

// generate hydra.yml in runtime directory.
func (c *Config) WriteHydraConfigFile(targetPath string) error {
	hydraUser := getOrDefault(c.Raw, "HYDRA_POSTGRES_USER", getOrDefault(c.Raw, "POSTGRES_USER", "hydra"))
	hydraPass := getOrDefault(c.Raw, "HYDRA_POSTGRES_PASSWORD", getOrDefault(c.Raw, "POSTGRES_PASSWORD", "hydra"))
	hydraHost := getOrDefault(c.Raw, "HYDRA_POSTGRES_HOST", "127.0.0.1")
	hydraPort := getOrDefault(c.Raw, "HYDRA_POSTGRES_PORT", "5432")
	hydraSSL := getOrDefault(c.Raw, "HYDRA_POSTGRES_SSLMODE", "disable")
	hydraDB := getOrDefault(c.Raw, "HYDRA_POSTGRES_DB", "hydra")

	dsn := fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=%s&max_conns=20&max_idle_conns=4",
		hydraUser, hydraPass, hydraHost, hydraPort, hydraDB, hydraSSL)

	systemSecret := getOrDefault(c.Raw, "HYDRA_SYSTEM_SECRET", "default_secret_change_me_in_prod")
	pairwiseSalt := getOrDefault(c.Raw, "HYDRA_PAIRWISE_SALT", "default_salt_change_me_in_prod")

	var logLevel string
	var leakSensitiveValues string
	if getOrDefault(c.Raw, "DEBUG", "false") == "true" {
		logLevel = "info"
		leakSensitiveValues = "true"
	} else {
		logLevel = "fatal"
		leakSensitiveValues = "false"
	}

	content := fmt.Sprintf(`serve:
  cookies:
    same_site_mode: Lax
dsn: %s
urls:
  self:
    issuer: https://oauth.%s
  consent: https://sso.%s/consent
  login: https://sso.%s/login
  logout: https://sso.%s/logout
  post_logout_redirect: https://sso.%s/exited
  device:
    verification: https://sso.%s/device/verify
    success: https://sso.%s/device/success

secrets:
  system:
    - %s

ttl:
  access_token: 60m
  authentication_session: %sh

log:
  level: %s
  leak_sensitive_values: %s

oidc:
  subject_identifiers:
    supported_types:
      - pairwise
      - public
    pairwise:
      salt: %s
`, dsn, c.Domain, c.Domain, c.Domain, c.Domain, c.Domain, c.Domain, c.Domain, systemSecret, c.SessionTime, logLevel, leakSensitiveValues, pairwiseSalt)

	return os.WriteFile(targetPath, []byte(content), 0644)
}

// -----------------------------------------------------------------------------
// CRYPTPAD CONFIG GENERATORS
// -----------------------------------------------------------------------------
func (c *Config) SetupCryptpadConfigs(cryptpadRuntimeDir string) error {
	storageDir := filepath.Join(c.DataDir, "storage", "cryptpad")

	if err := os.MkdirAll(storageDir, 0755); err != nil {
		return fmt.Errorf("failed to create cryptpad storage directory: %w", err)
	}

	placeholder := "AURION_DOMAIN_REPLACE_ME"
	targetDirs := []string{"customize", "lib", "www", "node_modules/cryptpad-server"}

	for _, dir := range targetDirs {
		targetPath := filepath.Join(cryptpadRuntimeDir, dir)

		if _, err := os.Stat(targetPath); os.IsNotExist(err) {
			continue
		}

		err := filepath.Walk(targetPath, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return err
			}

			ext := filepath.Ext(path)
			if ext == ".js" || ext == ".html" {
				content, err := os.ReadFile(path)
				if err != nil {
					return err
				}

				if strings.Contains(string(content), placeholder) {
					newContent := strings.ReplaceAll(string(content), placeholder, c.Domain)
					if err := os.WriteFile(path, []byte(newContent), info.Mode()); err != nil {
						return fmt.Errorf("failed to write replaced domain in %s: %w", path, err)
					}
				}
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("failed to replace domain placeholders in %s: %w", dir, err)
		}
	}

	persistentConfigPath := filepath.Join(storageDir, "config.js")
	persistentInfraPath := filepath.Join(storageDir, "infra.js")

	if _, err := os.Stat(persistentConfigPath); os.IsNotExist(err) {
		defaultConfigJS := fmt.Sprintf(`/* 
 * CryptPad Admin Configuration File
 * Location: %s
 * You can manually edit this file. It will be preserved across Aurion restarts.
 */
module.exports = {
	websocketPort: 3013,
    filePath: '%s',
    archivePath: '%s',
    pinPath: '%s',
    taskPath: '%s',
    blockPath: '%s',
    blobPath: '%s',
    blobStagingPath: '%s',
    decreePath: '%s',
    logPath: '%s',
	logToStdout: false,
	logLevel: 'info',
	logFeedback: false,
	verbose: false,
	installMethod: 'aurion-binary',
};
`,
			persistentConfigPath,
			filepath.Join(storageDir, "datastore"),
			filepath.Join(storageDir, "archive"),
			filepath.Join(storageDir, "pins"),
			filepath.Join(storageDir, "tasks"),
			filepath.Join(storageDir, "block"),
			filepath.Join(storageDir, "blob"),
			filepath.Join(storageDir, "blobstage"),
			filepath.Join(storageDir, "decrees"),
			filepath.Join(storageDir, "logs"),
		)

		if err := os.WriteFile(persistentConfigPath, []byte(defaultConfigJS), 0644); err != nil {
			return fmt.Errorf("failed to write initial admin config.js: %w", err)
		}
	}

	if _, err := os.Stat(persistentInfraPath); os.IsNotExist(err) {
		defaultInfraJS := fmt.Sprintf(`
	/* 
	* CryptPad Infrastructure Configuration File
	* Location: %s
	* You can manually edit this file. It will be preserved across Aurion restarts.
	*/

module.exports = {
    "public": {
        origin: 'https://pad.%s',
        sandboxOrigin: 'https://sand.%s',
        httpHost: '127.0.0.1',
        httpPort: 3010,
        httpSafePort: 3011,
        externalWebsocketURL: undefined,
        fileHost: undefined,
        httpServerId: "",
    },
    "front": [
        {
            host: "localhost",
            port: 3000,
        },
        {
            host: "localhost",
            port: 3001,
        }
    ],
    "core": [
        {
            host: "localhost",
            port: 3020,
        },
        {
            host: "localhost",
            port: 3021,
        }
    ],
    "storage": [
        {
            host: "localhost",
            port: 3050,
            wsPort: 3051,
        },
        {
            host: "localhost",
            port: 3031,
            wsPort: 3041,
        }
    ]
};
`,
			persistentInfraPath,
			c.Domain,
			c.Domain,
		)

		if err := os.WriteFile(persistentInfraPath, []byte(defaultInfraJS), 0644); err != nil {
			return fmt.Errorf("failed to write initial infra config.js: %w", err)
		}
	}

	configContent, err := os.ReadFile(persistentConfigPath)
	if err != nil {
		return fmt.Errorf("failed to read admin config.js: %w", err)
	}
	infraContent, err := os.ReadFile(persistentInfraPath)
	if err != nil {
		return fmt.Errorf("failed to read infra infra.js: %w", err)
	}

	runtimeConfigPath := filepath.Join(cryptpadRuntimeDir, "config", "config.js")
	if err := os.WriteFile(runtimeConfigPath, configContent, 0644); err != nil {
		return fmt.Errorf("failed to sync config.js to runtime: %w", err)
	}

	runtimeInfraPath := filepath.Join(cryptpadRuntimeDir, "config", "infra.js")
	if err := os.WriteFile(runtimeInfraPath, infraContent, 0644); err != nil {
		return fmt.Errorf("failed to sync infra.js to runtime: %w", err)
	}

	clientID := getOrDefault(c.Raw, "CRYPTPAD_OAUTH_CLIENT_ID", "cryptpad")
	clientSecret := getOrDefault(c.Raw, "CRYPTPAD_OAUTH_CLIENT_SECRET", "SECRET_CRYPTPAD_SSO")

	ssoJS := fmt.Sprintf(`module.exports = {
    enabled: true,
    enforced: true,
    cpPassword: true,
    forceCpPassword: true,
    list: [
        {
            name: 'Aurion SSO',
            type: 'oidc',
            url: 'https://oauth.%s',
            client_id: '%s',
            client_secret: '%s',
            jwt_alg: 'RS256',
            userinfo: false,
            username_claim: 'sub'
        }
    ]
};
`, c.Domain, clientID, clientSecret)

	if err := os.WriteFile(filepath.Join(cryptpadRuntimeDir, "config", "sso.js"), []byte(ssoJS), 0644); err != nil {
		return fmt.Errorf("failed to write sso.js: %w", err)
	}

	return nil
}

// -----------------------------------------------------------------------------
// ENV/ARGS HELPERS FOR RUNNER
// -----------------------------------------------------------------------------

// GetSSOEnv builds environment variables for the SSO Node service.
func (c *Config) GetSSOEnv() map[string]string {
	domainParts := strings.Split(c.Domain, ".")
	dcParts := make([]string, len(domainParts))
	for i, part := range domainParts {
		dcParts[i] = fmt.Sprintf("dc=%s", part)
	}
	defaultDnPattern := fmt.Sprintf("uid={username},ou=people,%s", strings.Join(dcParts, ","))

	return map[string]string{
		"PORT":                                    "3030",
		"NODE_ENV":                                "production",
		"DOMAIN":                                  c.Domain,
		"DATA_DIR":                                filepath.Join(c.DataDir, "storage", "sso"),
		"BASE_URL":                                fmt.Sprintf("https://sso.%s", c.Domain),
		"HYDRA_ADMIN_URL":                         getOrDefault(c.Raw, "HYDRA_ADMIN_URL", "http://127.0.0.1:4445"),
		"ORY_API_KEY":                             c.Raw["ORY_API_KEY"],
		"LDAP_URL":                                getOrDefault(c.Raw, "LDAP_URL", "ldap://127.0.0.1:3890"),
		"LDAP_USER_DN_PATTERN":                    getOrDefault(c.Raw, "LDAP_USER_DN_PATTERN", defaultDnPattern),
		"WEBMAIL_DOMAIN_WP":                       fmt.Sprintf("https://web.%s", c.Domain),
		"CRYPTPAD_DOMAIN_WP":                      fmt.Sprintf("https://pad.%s", c.Domain),
		"CORE_API_URL":                            fmt.Sprintf("https://api.%s", c.Domain),
		"CORE_API_INTERNAL_SECRET":                getOrDefault(c.Raw, "AURION_API_INTERNAL_SECRET", "default_internal_secret"),
		"OPAQUE_SERVER_SETUP":                     getOrDefault(c.Raw, "OPAQUE_SECRET", "QcHqVTRjuUfuM8Hlu6Zp6fd8WMDPYdDWekOh4flxWfHBpGTcyn1pS1TCEZNJ5wJ-mXYZjb539WJ9ShzGjyh2BMjhhl8WAOu_qkQ-o1_DX-_22g2Z7UEu1aGDs4-ZaG8LZgLGu41u3XOS9wF12EX0iJU1uzKGo1b-g50ZY4g7hQg"),
		"SESSION_SECRET":                          getOrDefault(c.Raw, "SESSION_SECRET", "shhshs89623303214687dyyrierrpreerer8er8er9erre8r2re2er0re0er2er6d8v8vvc6vc6fggf4g5"),
		"EXTERNAL_OIDC_ISSUER":                    getOrDefault(c.Raw, "EXTERNAL_OIDC_ISSUER", ""),
		"EXTERNAL_OIDC_CLIENT_ID":                 getOrDefault(c.Raw, "EXTERNAL_OIDC_CLIENT_ID", ""),
		"EXTERNAL_OIDC_CLIENT_SECRET":             getOrDefault(c.Raw, "EXTERNAL_OIDC_CLIENT_SECRET", ""),
		"EXTERNAL_OIDC_LOGOUT_URI":                getOrDefault(c.Raw, "EXTERNAL_OIDC_LOGOUT_URI", ""),
		"EXTERNAL_OIDC_FULL_LOGOUT_URI":           getOrDefault(c.Raw, "EXTERNAL_OIDC_FULL_LOGOUT_URI", ""),
		"MAIL_DOMAIN":                             getOrDefault(c.Raw, "MAIL_DOMAIN", c.Domain),
		"LDAP_ADMIN_BIND_DN":                      getOrDefault(c.Raw, "LDAP_ADMIN_BIND_DN", "uid=admin,ou=people,dc=example,dc=org"),
		"LDAP_ADMIN_BIND_PASSWORD":                getOrDefault(c.Raw, "LDAP_ADMIN_BIND_PASSWORD", "password"),
		"ALLOW_REGISTERING_WITH_VALIDATION_CHAIN": getOrDefault(c.Raw, "ALLOW_REGISTERING_WITH_VALIDATION_CHAIN", "false"),
		"RESERVED_NAMES_LIST_FILE_PATH":           getOrDefault(c.Raw, "RESERVED_NAMES_LIST_FILE_PATH", filepath.Join(c.DataDir, "storage", "reserved_names.txt")),
	}
}

// GetCoreAPIEnv builds environment variables for the Go Core API service.
func (c *Config) GetCoreAPIEnv() map[string]string {
	domainParts := strings.Split(c.Domain, ".")
	dcParts := make([]string, len(domainParts))
	for i, part := range domainParts {
		dcParts[i] = fmt.Sprintf("dc=%s", part)
	}
	baseDN := fmt.Sprintf("ou=people,%s", strings.Join(dcParts, ","))

	pgHost := getOrDefault(c.Raw, "AURION_POSTGRES_HOST", "localhost")
	pgPort := getOrDefault(c.Raw, "AURION_POSTGRES_PORT", "5432")
	pgUser := getOrDefault(c.Raw, "AURION_POSTGRES_USER", "aurionuser")
	pgPass := getOrDefault(c.Raw, "AURION_POSTGRES_PASSWORD", "AURION_DB_PASSWORD")
	pgDB := getOrDefault(c.Raw, "AURION_POSTGRES_DB", "auriondb")
	pgSSL := getOrDefault(c.Raw, "AURION_POSTGRES_SSLMODE", "disable")

	dbURL := c.Raw["CORE_API_DATABASE_URL"]
	if dbURL == "" {
		dbURL = fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=%s",
			pgUser, pgPass, pgHost, pgPort, pgDB, pgSSL)
	}

	allowedOrigins := fmt.Sprintf("https://web.%s,https://pad.%s,https://sand.%s,https://sso.%s",
		c.Domain, c.Domain, c.Domain, c.Domain)

	return map[string]string{
		"PORT":                "8070",
		"ENV":                 "production",
		"DOMAIN":              c.Domain,
		"DATA_DIR":            filepath.Join(c.DataDir, "storage", "core"),
		"DATABASE_URL":        dbURL,
		"DB_HOST":             pgHost,
		"DB_PORT":             pgPort,
		"DB_USER":             pgUser,
		"DB_PASSWORD":         pgPass,
		"DB_NAME":             pgDB,
		"DB_SSLMODE":          pgSSL,
		"JWT_SECRET":          getOrDefault(c.Raw, "AURION_JWT_SECRET", "default_jwt_secret"),
		"INTERNAL_SECRET":     getOrDefault(c.Raw, "AURION_API_INTERNAL_SECRET", "default_internal_secret"),
		"LDAP_URL":            getOrDefault(c.Raw, "LDAP_URL", "ldap://127.0.0.1:3890"),
		"LDAP_BASE_DN":        getOrDefault(c.Raw, "LDAP_BASE_DN", baseDN),
		"LDAP_USER_ATTR":      getOrDefault(c.Raw, "LDAP_USER_ATTR", "uid"),
		"ALLOWED_ORIGINS":     getOrDefault(c.Raw, "ALLOWED_ORIGINS", allowedOrigins),
		"STALWART_JMAP_URL":   getOrDefault(c.Raw, "STALWART_URL", ""),
		"STALWART_JMAP_TOKEN": getOrDefault(c.Raw, "STALWART_JMAP_TOKEN", ""),
		"CRYPTPAD_DATA_DIR":   filepath.Join(c.DataDir, "storage", "cryptpad"),
		"MAIL_DOMAIN":         getOrDefault(c.Raw, "MAIL_DOMAIN", c.Domain),
		"SESSION_TIME":        c.SessionTime,
		"MAX_DISK_QUOTA":      getOrDefault(c.Raw, "STALWART_MAX_DISK_QUOTA", "0"), // 1GB default
	}
}

// GetWebmailEnv builds environment variables for BulwarkMail / Web App.
func (c *Config) GetWebmailEnv() map[string]string {
	webmailDataDir := filepath.Join(c.DataDir, "storage", "webmail")

	return map[string]string{
		"PORT":                "3000",
		"HOSTNAME":            "0.0.0.0",
		"NODE_ENV":            "production",
		"SETTINGS_DATA_DIR":   filepath.Join(webmailDataDir, "settings"),
		"ADMIN_CONFIG_DIR":    filepath.Join(webmailDataDir, "admin"),
		"ADMIN_STATE_DIR":     filepath.Join(webmailDataDir, "admin-state"),
		"OAUTH_ENABLED":       "true",
		"OAUTH_ONLY":          "true",
		"OAUTH_CLIENT_ID":     getOrDefault(c.Raw, "WEBMAIL_OAUTH_CLIENT_ID", "stalwart"),
		"OAUTH_CLIENT_SECRET": getOrDefault(c.Raw, "WEBMAIL_OAUTH_CLIENT_SECRET", ""),
		"OAUTH_ISSUER_URL":    getOrDefault(c.Raw, "WEBMAIL_OAUTH_ISSUER_URL", fmt.Sprintf("https://oauth.%s", c.Domain)),
	}
}

func (c *Config) GetAdminEnv() map[string]string {
	domainParts := strings.Split(c.Domain, ".")
	dcParts := make([]string, len(domainParts))
	for i, part := range domainParts {
		dcParts[i] = fmt.Sprintf("dc=%s", part)
	}
	defaultDnPattern := fmt.Sprintf("ou=people,%s", strings.Join(dcParts, ","))
	defaultAdminDnPattern := fmt.Sprintf("uid=admin,ou=people,%s", strings.Join(dcParts, ","))
	return map[string]string{
		"PORT":                          "4000",
		"HOSTNAME":                      "0.0.0.0",
		"NODE_ENV":                      "production",
		"LDAP_URL":                      getOrDefault(c.Raw, "LDAP_URL", "ldap://127.0.0.1:3890"),
		"LDAP_USERS_DN":                 getOrDefault(c.Raw, "LDAP_USER_DN_PATTERN", defaultDnPattern),
		"LDAP_BIND_DN":                  getOrDefault(c.Raw, "LDAP_ADMIN_BIND_DN", defaultAdminDnPattern),                       //mandatory
		"LDAP_BIND_PASSWORD":            getOrDefault(c.Raw, "LDAP_ADMIN_BIND_PASSWORD", "set_LDAP_ADMIN_BIND_PASSWORD_please"), //mandatory
		"OIDC_ISSUER":                   getOrDefault(c.Raw, "CAPITOL_OIDC_ISSUER_URL", fmt.Sprintf("https://oauth.%s", c.Domain)),
		"OIDC_CLIENT_ID":                getOrDefault(c.Raw, "CAPITOL_OIDC_CLIENT_ID", "aurion_capitol"),
		"OIDC_CLIENT_SECRET":            getOrDefault(c.Raw, "CAPITOL_OAUTH_CLIENT_SECRET", ""), //mandatory
		"OIDC_REDIRECT_URI":             getOrDefault(c.Raw, "CAPITOL_OIDC_REDIRECT_URI", fmt.Sprintf("https://admin.%s/api/auth/callback", c.Domain)),
		"OIDC_USERNAME_CLAIM":           getOrDefault(c.Raw, "CAPITOL_OIDC_USERNAME_CLAIM", "sub"),
		"APP_SESSION_SECRET":            getOrDefault(c.Raw, "CAPITOL_APP_SESSION_SECRET", "default_session_secret"), //mandatory
		"CRYPTPAD_DATA_DIR":             filepath.Join(c.DataDir, "storage", "cryptpad"),
		"CRYPTPAD_DOMAIN":               fmt.Sprintf("pad.%s", c.Domain),
		"WEBMAIL_DOMAIN":                fmt.Sprintf("web.%s", c.Domain),
		"STALWART_JMAP_URL":             getOrDefault(c.Raw, "STALWART_URL", ""),
		"STALWART_JMAP_TOKEN":           getOrDefault(c.Raw, "STALWART_JMAP_TOKEN", ""),
		"INTERNAL_API_URL":              fmt.Sprintf("https://api.%s", c.Domain),
		"INTERNAL_SECRET":               getOrDefault(c.Raw, "AURION_API_INTERNAL_SECRET", "default_internal_secret"),
		"DEBUG":                         getOrDefault(c.Raw, "DEBUG", "false"),
		"RESERVED_NAMES_LIST_FILE_PATH": getOrDefault(c.Raw, "RESERVED_NAMES_LIST_FILE_PATH", filepath.Join(c.DataDir, "storage", "reserved_names.txt")),
	}
}

func getOrDefault(m map[string]string, key, fallback string) string {
	if val, ok := m[key]; ok && val != "" {
		return val
	}
	return fallback
}

func (c *Config) GetCoreAPIDSN() string {
	pgHost := getOrDefault(c.Raw, "AURION_POSTGRES_HOST", "localhost")
	pgPort := getOrDefault(c.Raw, "AURION_POSTGRES_PORT", "5432")
	pgUser := getOrDefault(c.Raw, "AURION_POSTGRES_USER", "aurionuser")
	pgPass := getOrDefault(c.Raw, "AURION_POSTGRES_PASSWORD", "AURION_DB_PASSWORD")
	pgDB := getOrDefault(c.Raw, "AURION_POSTGRES_DB", "auriondb")
	pgSSL := getOrDefault(c.Raw, "AURION_POSTGRES_SSLMODE", "disable")

	dbURL := c.Raw["CORE_API_DATABASE_URL"]
	if dbURL != "" {
		return dbURL
	}

	return fmt.Sprintf("postgres://%s:%s@%s:%s/%s?sslmode=%s",
		pgUser, pgPass, pgHost, pgPort, pgDB, pgSSL)
}
