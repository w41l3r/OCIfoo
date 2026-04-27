# OCIfoo

Oracle Cloud Infrastructure (OCI) Object Storage bucket enumerator for bug bounty and security research.

> **Why HTTP and not DNS?**
> OCI Object Storage URLs follow `objectstorage.<region>.oraclecloud.com/n/<namespace>/b/<bucket>/o` — there's no per-bucket DNS record to probe. Existence is detected entirely via HTTP response codes and JSON error bodies.

## Key difference from S3 / GCS / Azure: the namespace

Every OCI tenancy has a unique **namespace** — a short identifier required in every Object Storage URL. Without it, no bucket URL can be constructed. This is the main structural difference versus the other cloud providers.

```
https://objectstorage.<region>.oraclecloud.com/n/<namespace>/b/<bucket>/o
                                                  ^^^^^^^^^^^
                                              must be known upfront
```

OCIfoo handles this in two ways:

- **`-ns <value>`** — pass a known namespace string, or a file with multiple namespaces to try
- **`-auth` without `-ns`** — when OCI credentials are available, the tool runs `oci os ns get` and auto-discovers the tenancy namespace before starting enumeration

### Finding the namespace

| Source | Where to look |
|--------|---------------|
| App configs / mobile apps | Network traffic, APKs, IPAs, JS bundles — search for `objectstorage.*.oraclecloud.com` |
| Leaked environment variables | `OCI_NAMESPACE`, `OBJECT_STORAGE_NAMESPACE`, `OCI_OS_NAMESPACE` |
| Certificate transparency | `crt.sh` — search `*.objectstorage.*.oraclecloud.com` |
| Source code / repos | `~/.oci/config` committed by mistake; grep for `objectstorage.` |
| OCI CLI + leaked credentials | `oci os ns get` returns the tenancy namespace in one call |
| `-auth` flag | OCIfoo auto-discovers it when credentials are configured |

## How it works

1. **Bucket probe** — sends an anonymous `GET` to `/n/<namespace>/b/<bucket>/o?limit=20` and classifies the response.
2. **Path brute-force** *(optional, `-paths`)* — for every confirmed bucket, tests each word as an object prefix ("directory" listing) and as an exact object key.
3. **Write permission check** *(optional, `-check-write`)* — attempts an anonymous `PUT` of a temporary object and immediately `DELETE`s it on success.
4. **Authenticated probe** *(optional, `-auth`)* — runs `oci os object list` using the active OCI CLI session to test access with real credentials.

## Installation

Requires Go 1.18+.

```bash
git clone https://github.com/YOUR_USER/OCIfoo
cd OCIfoo
go build -o ocifoo .
```

For authenticated mode, also install the [OCI CLI](https://docs.oracle.com/en-us/iaas/Content/API/SDKDocs/cliinstall.htm).

## Usage

```bash
./ocifoo -ns <namespace> -w wordlist.txt [options]
```

### Options

| Flag | Default | Description |
|------|---------|-------------|
| `-ns` | — | Namespace string **or** file with namespaces (one per line); auto-discovered when `-auth` is set and `-ns` is omitted |
| `-region` | `us-ashburn-1` | OCI region to probe |
| `-regions` | — | File with regions to probe (one per line; overrides `-region`) |
| `-w` | *(required)* | Wordlist for bucket names (one per line) |
| `-paths` | — | Wordlist for path/directory brute-force on found buckets |
| `-path-threads` | `10` | Concurrent path probes per bucket |
| `-t` | `50` | Concurrent bucket threads |
| `-timeout` | `5` | HTTP timeout in seconds (auth probe uses a fixed 30 s) |
| `-prefix` | — | Prefix to prepend to every bucket word (e.g. `acme-`) |
| `-suffix` | — | Suffix to append to every bucket word (e.g. `-prod`) |
| `-found` | `false` | Only print buckets that exist (suppress 404s) |
| `-check-write` | `false` | Test anonymous write access (PUT + immediate DELETE) |
| `-auth` | `false` | Authenticated mode: test access via `oci` CLI |
| `-o` | — | Save hits to output file (only writes existing buckets) |
| `-q` | `false` | Quiet mode — suppress banner and summary |

### Examples

```bash
# Basic enumeration with a known namespace
./ocifoo -ns acme-namespace -region us-ashburn-1 -w wordlists/buckets.txt -found

# File of namespaces (e.g. collected from cert scans)
./ocifoo -ns wordlists/namespaces.txt -region us-ashburn-1 -w wordlists/buckets.txt -found

# Single namespace across all OCI regions
./ocifoo -ns acme-namespace -regions wordlists/regions.txt -w wordlists/buckets.txt -found

# Path brute-force + write check
./ocifoo -ns acme-namespace -region us-ashburn-1 -w wordlists/buckets.txt -paths wordlists/paths.txt -check-write -found

# Leaked credentials — auto-discover namespace, then enumerate
./ocifoo -auth -region us-ashburn-1 -w wordlists/buckets.txt -found

# Leaked credentials — full coverage: all regions, paths, write check
./ocifoo -auth -regions wordlists/regions.txt -w wordlists/buckets.txt -paths wordlists/paths.txt -check-write -found

# Target-specific prefix + suffix
./ocifoo -ns acme -region eu-frankfurt-1 -prefix "acme-" -w wordlists/buckets.txt -found

# Full pipeline, quiet mode, output to file
./ocifoo -ns acme -region us-ashburn-1 -w wordlists/buckets.txt -paths wordlists/paths.txt -check-write -found -o hits.txt -q
```

## Output

### Anonymous mode with path brute-force

```
[ ] objectstorage.us-ashburn-1.oraclecloud.com/n/acme/b/nonexistent
[+] objectstorage.us-ashburn-1.oraclecloud.com/n/acme/b/target-prod    401 NotAuthenticated
    [---] /logs    → 401/403 access denied
    [---] /config  → 401/403 access denied
[+] objectstorage.us-ashburn-1.oraclecloud.com/n/acme/b/target-infra   403 NotAuthorized
[!] objectstorage.us-ashburn-1.oraclecloud.com/n/acme/b/target-backup  LISTING ENABLED — 18 object(s)
    keys: db-dump-2024.sql.gz, users.csv, config/secrets.env, logs/app.log, ...
    [DIR] /logs/        → 12 object(s)
    [DIR] /backups/     → 6 object(s)
    [OBJ] /config.json  → object exists

[*] done — checked: 400 | found: 3 | public: 1
```

### With write check (`-check-write`)

```
[!] objectstorage.us-ashburn-1.oraclecloud.com/n/acme/b/target-backup  LISTING ENABLED — 18 object(s)
    keys: db-dump-2024.sql.gz, users.csv, config/secrets.env
    [WR!] write access confirmed — object uploaded and deleted
    [DIR] /logs/    → 12 object(s)
    [DIR] /backups/ → 6 object(s)

[*] done — checked: 400 | found: 3 | public: 1 | write-access: 1
```

### Authenticated mode (`-auth`) with namespace auto-discovery

```
[*] oci: authenticated — tenancy namespace: acme-namespace
[*] namespace auto-discovered: acme-namespace
[*] auth mode enabled — authenticated probes will run on discovered buckets

[+] objectstorage.us-ashburn-1.oraclecloud.com/n/acme/b/target-prod    401 NotAuthenticated
    [AUTH] ACCESS GRANTED — 20 object(s): db-backup-2024.sql.gz, users.csv, secrets.env, ...
[+] objectstorage.us-ashburn-1.oraclecloud.com/n/acme/b/target-infra   403 NotAuthorized
    [AUTH] access denied — NotAuthorized: Authorization failed or requested resource does not exist

[*] done — checked: 400 | found: 3 | public: 1 | auth-access: 1
```

### Multi-namespace / multi-region scope preview

```
[*] probing: 3 namespace(s) × 40 region(s) × 150 bucket(s) = 18000 jobs
```

### Tag reference

| Tag | Meaning |
|-----|---------|
| `[ ]` | `404 BucketNotFound` / `NamespaceNotFound` — does not exist |
| `[+]` | Bucket exists — access denied (`401` or `403`) |
| `[!]` | Bucket exists — **anonymous listing enabled** (critical finding) |
| `[WR!]` | **Anonymous write confirmed** — object uploaded and deleted (critical finding) |
| `[DIR]` | Path prefix is non-empty — has objects or sub-prefixes |
| `[OBJ]` | Path is a directly accessible object key |
| `[DIR+OBJ]` | Non-empty prefix AND an exact object at the same key |
| `[---]` | Path exists but access denied (`401`/`403`) |
| `[AUTH] ACCESS GRANTED` | Authenticated access confirmed — object list included |
| `[AUTH] access denied` | Credentials don't have access to this bucket |

## HTTP status reference

| HTTP | OCI Code | Meaning |
|------|----------|---------|
| `200` + `{"objects": [...]}` | — | **Public** — anonymous listing enabled |
| `401` | `NotAuthenticated` | Bucket exists, authentication required |
| `403` | `NotAuthorized` | Bucket exists, insufficient permissions |
| `404` | `BucketNotFound` | Bucket does not exist (or namespace/region mismatch) |
| `404` | `NamespaceNotFound` | Namespace does not exist — all buckets in this ns can be skipped |

> **`401` vs `403`**: OCI returns `401 NotAuthenticated` for completely unauthenticated access to private buckets — unlike S3/GCS which return `403`. Both confirm the bucket exists. Use `-auth` to follow up on any `[+]` finding.

## Write permission check (`-check-write`)

When `-check-write` is set, the tool sends an anonymous `PUT` on every confirmed bucket:

```
PUT https://objectstorage.<region>.oraclecloud.com/n/<namespace>/b/<bucket>/o/ocifoo-writetest-<timestamp>.txt
Content-Type: text/plain
Body: security-research-write-test
```

| Response | Meaning |
|----------|---------|
| `200 OK` | **Write allowed** — the object was uploaded; a `DELETE` is immediately sent to clean up |
| `401` / `403` | Write denied |

> **Impact**: Anonymous write in OCI Object Storage allows arbitrary file uploads, data injection into OCI Data Flow jobs and Data Integration pipelines, and can overwrite objects consumed by OCI Functions or application deployments. Always report as critical severity.

## Authenticated mode (`-auth`)

When `-auth` is set, the tool:

1. Checks that `oci` is in `PATH` (fails fast with install link if not found).
2. Runs `oci os ns get` to validate credentials — if `-ns` was omitted, the returned namespace is used automatically.
3. After confirming a bucket exists, runs:
   ```
   oci os object list --namespace-name <ns> --bucket-name <bucket> --limit 20 --output json
   ```
4. On success, lists up to 20 object keys.
5. On failure, extracts and displays the OCI error code.

**Credential setup:**

```bash
# Interactive setup (creates ~/.oci/config)
oci setup config
./ocifoo -auth -region us-ashburn-1 -w wordlists/buckets.txt

# Leaked API key — populate ~/.oci/config:
# [DEFAULT]
# user=ocid1.user.oc1..aaaaa...
# fingerprint=xx:xx:xx:xx:...
# tenancy=ocid1.tenancy.oc1..aaaaa...
# region=us-ashburn-1
# key_file=/path/to/leaked_private.pem
./ocifoo -auth -w wordlists/buckets.txt   # region and namespace auto-detected

# Instance Principal (OCI Compute / Container Instance)
export OCI_CLI_AUTH=instance_principal
./ocifoo -auth -region us-ashburn-1 -w wordlists/buckets.txt

# Resource Principal (OCI Functions)
export OCI_CLI_AUTH=resource_principal
./ocifoo -auth -region us-ashburn-1 -w wordlists/buckets.txt
```

**Use cases:**
- Simulate an insider-threat scenario with valid OCI user credentials
- Test access with a leaked OCI API key (`user` OCID + `fingerprint` + private key file)
- Validate the blast radius of a compromised Instance Principal or service account
- Auto-discover namespace from stolen credentials before starting enumeration — no prior knowledge needed

> Use `-t 10` or lower when running with `-auth` to avoid spawning too many concurrent `oci` processes.

## Multi-namespace / multi-region mode

`-ns` accepts either a literal namespace string or a file with one namespace per line. The tool auto-detects which one was provided:

```bash
# Single namespace
./ocifoo -ns axjkleuoqnpz -region us-ashburn-1 -w wordlists/buckets.txt

# Multiple namespaces from a file
./ocifoo -ns wordlists/namespaces.txt -region us-ashburn-1 -w wordlists/buckets.txt
```

`-regions` probes every namespace across all listed regions:

```bash
# Full OCI coverage — all public regions
./ocifoo -ns wordlists/namespaces.txt -regions wordlists/regions.txt -w wordlists/buckets.txt
```

The total job count is printed before enumeration starts:
```
[*] probing: 2 namespace(s) × 40 region(s) × 150 bucket(s) = 12000 jobs
```

## Concurrency model

```
outer pool (-t threads)
  └─ per job (namespace × region × bucket): HTTP probe
       └─ if bucket exists:
            └─ if -check-write: PUT object → DELETE object
            └─ if -paths set:
                 inner pool (-path-threads per bucket)
                   └─ per path: GET prefix listing + HEAD object key (parallel)
            └─ if -auth set:
                 oci os object list (30 s timeout)
```

With `-t 30` and `-path-threads 20`, up to 30 buckets and 600 path requests may be in-flight simultaneously. When using `-regions` with many regions, increase `-t` proportionally.

## Comparison with S3freak and GCSleaks

| Aspect | S3freak | GCSleaks | OCIfoo |
|--------|---------|----------|--------|
| Endpoint | `<bucket>.s3.amazonaws.com` | `storage.googleapis.com/<bucket>` | `objectstorage.<region>.oraclecloud.com/n/<ns>/b/<bucket>/o` |
| Namespace / account | Implicit (global bucket names) | Implicit | **Explicit** (`-ns` required) |
| Region | Auto-detected via `301` redirect | Global (single endpoint) | Required input |
| Response format | XML | XML | **JSON** |
| Private bucket response | `403 AccessDenied` | `403 AccessDenied` | **`401 NotAuthenticated`** |
| Special existence signal | `403 AllAccessDisabled` | `403 UserProjectMissing` | `404 NamespaceNotFound` |
| Auth CLI | `aws s3api list-objects-v2` | `gcloud storage ls` | `oci os object list` |
| Namespace auto-discovery | — | — | **`oci os ns get`** (via `-auth`) |

## Wordlist tips

### Bucket names (`-w`)
- Use `wordlists/buckets.txt` as a starting point — covers OCI-specific services, backups, data pipelines, DevOps, and more
- Target-specific with `-prefix`/`-suffix`: `acme-prod`, `acme-backup`, `acme-dataflow`
- Common OCI patterns: `<service>-backup`, `<project>-<env>`, `<org>-object-storage`, `db-backup`, `oci-logs`
- OCI customers skew enterprise — expect naming like `terraform-state`, `autonomous-db-backup`, `goldengate-deployments`

### Paths (`-paths`)
- Use `wordlists/paths.txt` as a starting point — covers OCI-specific service names plus standard log/backup/config paths
- Add target-specific paths: compartment names, OCI service resource names, project codenames

### Regions (`-regions`)
- Use `wordlists/regions.txt` for full coverage — 40 OCI public regions
- Prioritise by target geography: `us-ashburn-1` (Ashburn, US East) and `eu-frankfurt-1` are the most common commercial deployments
- For Brazilian targets: `sa-saopaulo-1`, `sa-vinhedo-1`
- For APAC targets: `ap-sydney-1`, `ap-tokyo-1`, `ap-singapore-1`, `ap-mumbai-1`

## Legal

This tool is intended for use on systems you own or have explicit written authorization to test. Unauthorized access to or enumeration of third-party OCI Object Storage buckets may violate the Oracle Cloud Terms of Use, computer fraud laws, and bug bounty program rules of engagement. Always operate within the defined scope of your engagement.
