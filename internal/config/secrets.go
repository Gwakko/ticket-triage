package config

import "os"

// SecretLookup reads the value of a provider secret by the variable name given in routing.json
// (api_key_env). The composition root receives it from here so that the process environment is
// read only by this package (00 section 7).
type SecretLookup func(name string) (value string, ok bool)

// EnvSecrets is the SecretLookup backed by the process environment.
func EnvSecrets(name string) (string, bool) { return os.LookupEnv(name) }
