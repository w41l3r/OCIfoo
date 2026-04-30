package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// ── Types ─────────────────────────────────────────────────────────────────────

type job struct {
	Namespace string
	Region    string
	Bucket    string
}

type PathResult struct {
	Path     string
	IsDir    bool
	IsObj    bool
	Denied   bool
	ObjCount int
}

type Result struct {
	Namespace    string
	Region       string
	Bucket       string
	Exists       bool
	Public       bool
	ObjCount     int
	SampleKeys   []string
	PublicMsg    string
	Paths        []PathResult
	WriteAllowed bool
	WriteMsg     string
	AuthChecked  bool
	AuthOK       bool
	AuthObjects  []string
	AuthMsg      string
}

// OCI JSON response shapes.
type ociListing struct {
	Objects []struct {
		Name string `json:"name"`
	} `json:"objects"`
	Prefixes      []string `json:"prefixes"`
	NextStartWith string   `json:"nextStartWith"`
}

type ociError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// ── Flags ─────────────────────────────────────────────────────────────────────

var (
	flagNS         = flag.String("ns", "", "namespace string or file with namespaces (one per line); auto-discovered when -auth is set and -ns is omitted")
	flagRegion     = flag.String("region", "us-ashburn-1", "OCI region (e.g. us-ashburn-1)")
	flagRegions    = flag.String("regions", "", "file with regions to probe (one per line; overrides -region)")
	flagWordlist   = flag.String("w", "", "wordlist for bucket names (one per line)")
	flagPaths      = flag.String("paths", "", "wordlist for path/directory brute-force on found buckets")
	flagPathThread = flag.Int("path-threads", 10, "concurrent path probes per bucket")
	flagThreads    = flag.Int("t", 50, "concurrent bucket threads")
	flagOutput     = flag.String("o", "", "output file for hits (optional)")
	flagTimeout    = flag.Int("timeout", 5, "HTTP timeout in seconds (auth probe uses a fixed 30 s)")
	flagOnlyFound  = flag.Bool("found", false, "only print buckets that exist (suppress 404s)")
	flagQuiet      = flag.Bool("q", false, "suppress banner and summary")
	flagPrefix     = flag.String("prefix", "", "prefix to prepend to every bucket word (e.g. acme-)")
	flagSuffix     = flag.String("suffix", "", "suffix to append to every bucket word (e.g. -prod)")
	flagCheckWrite = flag.Bool("check-write", false, "test anonymous write access on discovered buckets (PUT + immediate DELETE)")
	flagAuth       = flag.Bool("auth", false, "authenticated mode: use 'oci' CLI to test access")
)

// ── Main ──────────────────────────────────────────────────────────────────────

func main() {
	flag.Parse()

	if !*flagQuiet {
		printBanner()
	}

	if *flagWordlist == "" {
		fmt.Fprintln(os.Stderr, "[!] use -w <wordlist>")
		flag.Usage()
		os.Exit(1)
	}

	// Auth setup — also auto-discovers namespace when -ns is omitted.
	var autoNS string
	if *flagAuth {
		if err := checkOCICLI(); err != nil {
			fmt.Fprintf(os.Stderr, "[!] %v\n", err)
			os.Exit(1)
		}
		if err := checkOCICredentials(*flagQuiet); err != nil {
			fmt.Fprintf(os.Stderr, "[!] %v\n", err)
			os.Exit(1)
		}
		if *flagNS == "" {
			ns, err := discoverNamespace()
			if err != nil {
				fmt.Fprintf(os.Stderr, "[!] could not auto-discover namespace: %v\n  tip: use -ns <namespace> explicitly\n", err)
				os.Exit(1)
			}
			autoNS = ns
			if !*flagQuiet {
				fmt.Fprintf(os.Stderr, "[*] namespace auto-discovered: %s\n", autoNS)
			}
		}
		if !*flagQuiet {
			fmt.Fprintln(os.Stderr, "[*] auth mode enabled — authenticated probes will run on discovered buckets")
		}
	}

	if *flagNS == "" && autoNS == "" {
		fmt.Fprintln(os.Stderr, "[!] use -ns <namespace> (or -auth to auto-discover from OCI credentials)")
		os.Exit(1)
	}

	// Load namespaces.
	var namespaces []string
	if autoNS != "" {
		namespaces = []string{autoNS}
	} else {
		var err error
		namespaces, err = loadStringOrFile(*flagNS)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[!] cannot load namespaces: %v\n", err)
			os.Exit(1)
		}
	}

	// Load regions.
	var regions []string
	if *flagRegions != "" {
		var err error
		regions, err = loadWordlist(*flagRegions)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[!] cannot open regions file: %v\n", err)
			os.Exit(1)
		}
	} else {
		regions = []string{*flagRegion}
	}

	// Load paths wordlist.
	var paths []string
	if *flagPaths != "" {
		var err error
		paths, err = loadWordlist(*flagPaths)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[!] cannot open paths wordlist: %v\n", err)
			os.Exit(1)
		}
		if !*flagQuiet {
			fmt.Fprintf(os.Stderr, "[*] path wordlist loaded: %d entries\n", len(paths))
		}
	}

	bucketWords, err := loadWordlist(*flagWordlist)
	if err != nil {
		fmt.Fprintf(os.Stderr, "[!] cannot open wordlist: %v\n", err)
		os.Exit(1)
	}

	if !*flagQuiet {
		total := len(namespaces) * len(regions) * len(bucketWords)
		fmt.Fprintf(os.Stderr, "[*] probing: %d namespace(s) × %d region(s) × %d bucket(s) = %d jobs\n",
			len(namespaces), len(regions), len(bucketWords), total)
	}

	var outFile *os.File
	if *flagOutput != "" {
		outFile, err = os.Create(*flagOutput)
		if err != nil {
			fmt.Fprintf(os.Stderr, "[!] cannot create output file: %v\n", err)
			os.Exit(1)
		}
		defer outFile.Close()
	}

	timeout := time.Duration(*flagTimeout) * time.Second
	httpClient := &http.Client{
		Timeout: timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	jobs := make(chan job, *flagThreads*2)
	results := make(chan Result, *flagThreads*2)

	var wg sync.WaitGroup
	for i := 0; i < *flagThreads; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := range jobs {
				results <- probe(j, paths, httpClient)
			}
		}()
	}

	go func() {
		wg.Wait()
		close(results)
	}()

	go func() {
		for _, ns := range namespaces {
			for _, region := range regions {
				for _, word := range bucketWords {
					jobs <- job{
						Namespace: ns,
						Region:    region,
						Bucket:    *flagPrefix + word + *flagSuffix,
					}
				}
			}
		}
		close(jobs)
	}()

	total, found, public, writeOK, authOK := 0, 0, 0, 0, 0
	for r := range results {
		total++
		if *flagOnlyFound && !r.Exists {
			continue
		}
		if r.Exists {
			found++
		}
		if r.Public {
			public++
		}
		if r.WriteAllowed {
			writeOK++
		}
		if r.AuthOK {
			authOK++
		}
		out := formatResult(r)
		fmt.Println(out)
		if outFile != nil && r.Exists {
			fmt.Fprintln(outFile, out)
		}
	}

	if !*flagQuiet {
		summary := fmt.Sprintf("\n[*] done — checked: %d | found: %d | public: %d", total, found, public)
		if *flagCheckWrite {
			summary += fmt.Sprintf(" | write-access: %d", writeOK)
		}
		if *flagAuth {
			summary += fmt.Sprintf(" | auth-access: %d", authOK)
		}
		fmt.Fprintln(os.Stderr, summary)
	}
}

// ── Bucket probe ──────────────────────────────────────────────────────────────

func probe(j job, paths []string, client *http.Client) Result {
	r := Result{Namespace: j.Namespace, Region: j.Region, Bucket: j.Bucket}

	// List objects — confirms existence and access level in one request.
	url := fmt.Sprintf("https://objectstorage.%s.oraclecloud.com/n/%s/b/%s/o?limit=20",
		j.Region, j.Namespace, j.Bucket)

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, url, nil)
	resp, err := client.Do(req)
	if err != nil {
		return r
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 65536))
	bodyStr := string(body)
	ociCode := extractOCICode(bodyStr)

	switch {
	case resp.StatusCode == 200:
		r.Exists = true
		r.Public = true
		r.ObjCount, r.SampleKeys = parseObjects(bodyStr, 5)
		if r.ObjCount == 0 {
			r.PublicMsg = "LISTING ENABLED — bucket is empty"
		} else {
			r.PublicMsg = fmt.Sprintf("LISTING ENABLED — %d object(s)", r.ObjCount)
		}

	case resp.StatusCode == 401:
		r.Exists = true
		r.PublicMsg = "401 NotAuthenticated"

	case resp.StatusCode == 403:
		r.Exists = true
		if ociCode != "" {
			r.PublicMsg = "403 " + ociCode
		} else {
			r.PublicMsg = "403 NotAuthorized"
		}

	case resp.StatusCode == 404:
		// BucketNotFound or NamespaceNotFound — nothing to do.
		return r

	default:
		return r
	}

	if r.Exists {
		if *flagCheckWrite {
			r.WriteAllowed, r.WriteMsg = probeWrite(j, client)
		}
		if len(paths) > 0 {
			r.Paths = probePaths(j, paths, client, *flagPathThread)
		}
		if *flagAuth {
			probeOCI(&r, j)
		}
	}

	return r
}

// ── Write permission check ────────────────────────────────────────────────────

func probeWrite(j job, client *http.Client) (bool, string) {
	key := fmt.Sprintf("ocifoo-writetest-%d.txt", time.Now().UnixNano())
	targetURL := fmt.Sprintf("https://objectstorage.%s.oraclecloud.com/n/%s/b/%s/o/%s",
		j.Region, j.Namespace, j.Bucket, key)
	payload := "security-research-write-test"

	req, _ := http.NewRequestWithContext(context.Background(), http.MethodPut, targetURL,
		strings.NewReader(payload))
	req.Header.Set("Content-Type", "text/plain")
	req.ContentLength = int64(len(payload))

	resp, err := client.Do(req)
	if err != nil {
		return false, ""
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	if resp.StatusCode == 200 {
		delReq, _ := http.NewRequestWithContext(context.Background(), http.MethodDelete, targetURL, nil)
		delResp, err := client.Do(delReq)
		if err == nil {
			io.Copy(io.Discard, delResp.Body)
			delResp.Body.Close()
		}
		return true, "write access confirmed — object uploaded and deleted"
	}

	return false, ""
}

// ── Path brute-force ──────────────────────────────────────────────────────────

func probePaths(j job, paths []string, client *http.Client, threads int) []PathResult {
	jobsCh := make(chan string, len(paths))
	for _, p := range paths {
		jobsCh <- p
	}
	close(jobsCh)

	resultsCh := make(chan PathResult, len(paths))

	if threads > len(paths) {
		threads = len(paths)
	}

	var wg sync.WaitGroup
	for i := 0; i < threads; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for path := range jobsCh {
				pr := probeOnePath(j, path, client)
				if pr.IsDir || pr.IsObj || pr.Denied {
					resultsCh <- pr
				}
			}
		}()
	}

	wg.Wait()
	close(resultsCh)

	var out []PathResult
	for pr := range resultsCh {
		out = append(out, pr)
	}
	return out
}

func probeOnePath(j job, path string, client *http.Client) PathResult {
	pr := PathResult{Path: path}
	base := fmt.Sprintf("https://objectstorage.%s.oraclecloud.com/n/%s/b/%s",
		j.Region, j.Namespace, j.Bucket)

	// 1. Prefix listing: GET /o?prefix=<path>/&delimiter=/
	prefixURL := fmt.Sprintf("%s/o?prefix=%s/&delimiter=/&limit=20", base, path)
	req, _ := http.NewRequestWithContext(context.Background(), http.MethodGet, prefixURL, nil)
	resp, err := client.Do(req)
	if err == nil {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		resp.Body.Close()

		switch resp.StatusCode {
		case 200:
			n, _ := parseObjects(string(body), 0)
			var listing ociListing
			if json.Unmarshal(body, &listing) == nil {
				if n > 0 || len(listing.Prefixes) > 0 {
					pr.IsDir = true
					pr.ObjCount = n
				}
			}
		case 401, 403:
			pr.Denied = true
		}
	}

	// 2. Object existence: HEAD /o/<path>
	headURL := fmt.Sprintf("%s/o/%s", base, path)
	reqHead, _ := http.NewRequestWithContext(context.Background(), http.MethodHead, headURL, nil)
	respHead, err := client.Do(reqHead)
	if err == nil {
		respHead.Body.Close()
		switch respHead.StatusCode {
		case 200:
			pr.IsObj = true
		case 401, 403:
			pr.Denied = true
		}
	}

	return pr
}

// ── OCI CLI probe ─────────────────────────────────────────────────────────────

func probeOCI(r *Result, j job) {
	r.AuthChecked = true

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cmd := exec.CommandContext(ctx, "oci", "os", "object", "list",
		"--namespace-name", j.Namespace,
		"--bucket-name", j.Bucket,
		"--limit", "20",
		"--output", "json")

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		r.AuthMsg = extractOCICLIError(stderr.String())
		return
	}

	r.AuthOK = true

	var out struct {
		Data []struct {
			Name string `json:"name"`
		} `json:"data"`
	}
	if json.Unmarshal(stdout.Bytes(), &out) == nil {
		for _, obj := range out.Data {
			r.AuthObjects = append(r.AuthObjects, obj.Name)
		}
	}
}

func checkOCICLI() error {
	if _, err := exec.LookPath("oci"); err != nil {
		return fmt.Errorf("'oci' CLI not found in PATH\nInstall: https://docs.oracle.com/en-us/iaas/Content/API/SDKDocs/cliinstall.htm")
	}
	return nil
}

func checkOCICredentials(quiet bool) error {
	out, err := exec.Command("oci", "os", "ns", "get", "--output", "json").Output()
	if err != nil {
		return fmt.Errorf("OCI credentials not configured or invalid\n" +
			"Options:\n" +
			"  - Run 'oci setup config' to configure ~/.oci/config\n" +
			"  - Set OCI_CLI_AUTH=instance_principal for OCI compute instances\n" +
			"  - Export a service account key and set OCI_CLI_KEY_FILE")
	}
	if !quiet {
		var ns struct {
			Data string `json:"data"`
		}
		if json.Unmarshal(out, &ns) == nil && ns.Data != "" {
			fmt.Fprintf(os.Stderr, "[*] oci: authenticated — tenancy namespace: %s\n", ns.Data)
		}
	}
	return nil
}

func discoverNamespace() (string, error) {
	out, err := exec.Command("oci", "os", "ns", "get", "--output", "json").Output()
	if err != nil {
		return "", err
	}
	var ns struct {
		Data string `json:"data"`
	}
	if err := json.Unmarshal(out, &ns); err != nil || ns.Data == "" {
		return "", fmt.Errorf("unexpected output from 'oci os ns get'")
	}
	return ns.Data, nil
}

func extractOCICLIError(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "unknown error"
	}
	// OCI CLI prints structured errors on stderr as JSON or plain text.
	var e struct {
		Message string `json:"message"`
		Code    string `json:"code"`
	}
	if json.Unmarshal([]byte(raw), &e) == nil && e.Message != "" {
		if e.Code != "" {
			return e.Code + ": " + firstLine(e.Message)
		}
		return firstLine(e.Message)
	}
	return firstLine(raw)
}

// ── JSON / string helpers ─────────────────────────────────────────────────────

func extractOCICode(body string) string {
	var e ociError
	if json.Unmarshal([]byte(body), &e) == nil {
		return e.Code
	}
	return ""
}

// parseObjects returns the object count and up to max sample key names.
// When max == 0, only the count is returned.
func parseObjects(body string, max int) (int, []string) {
	var listing ociListing
	if err := json.Unmarshal([]byte(body), &listing); err != nil {
		return 0, nil
	}
	n := len(listing.Objects)
	if max == 0 || n == 0 {
		return n, nil
	}
	end := max
	if end > n {
		end = n
	}
	keys := make([]string, end)
	for i := 0; i < end; i++ {
		keys[i] = listing.Objects[i].Name
	}
	return n, keys
}

// loadStringOrFile reads a file if the value is an existing path, otherwise
// returns the value as a single-element slice.
func loadStringOrFile(value string) ([]string, error) {
	f, err := os.Open(value)
	if err != nil {
		// Not a file — treat as literal string.
		return []string{value}, nil
	}
	defer f.Close()
	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" && !strings.HasPrefix(line, "#") {
			lines = append(lines, line)
		}
	}
	if len(lines) == 0 {
		return nil, fmt.Errorf("file %q is empty or has no valid entries", value)
	}
	return lines, scanner.Err()
}

func loadWordlist(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		lines = append(lines, line)
	}
	return lines, scanner.Err()
}

func firstLine(s string) string {
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		return strings.TrimSpace(s[:idx])
	}
	return strings.TrimSpace(s)
}

// ── Output ────────────────────────────────────────────────────────────────────

func bucketURL(r Result) string {
	return fmt.Sprintf("objectstorage.%s.oraclecloud.com/n/%s/b/%s",
		r.Region, r.Namespace, r.Bucket)
}

func formatResult(r Result) string {
	if !r.Exists {
		return fmt.Sprintf("[ ] %s", bucketURL(r))
	}

	tag := "[+]"
	if r.Public {
		tag = "[!]"
	}

	access := r.PublicMsg
	if access == "" {
		access = "no response detail"
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("%s %s  %s", tag, bucketURL(r), access))

	if r.Public && len(r.SampleKeys) > 0 {
		sb.WriteString("\n    keys: " + strings.Join(r.SampleKeys, ", "))
	}

	if r.WriteAllowed {
		sb.WriteString("\n    [WR!] " + r.WriteMsg)
	}

	for _, pr := range r.Paths {
		sb.WriteString("\n    " + formatPathResult(pr))
	}

	if r.AuthChecked {
		if r.AuthOK {
			if len(r.AuthObjects) == 0 {
				sb.WriteString("\n    [AUTH] ACCESS GRANTED — bucket accessible (empty or no list permission)")
			} else {
				sb.WriteString(fmt.Sprintf("\n    [AUTH] ACCESS GRANTED — %d object(s): %s",
					len(r.AuthObjects), strings.Join(r.AuthObjects, ", ")))
			}
		} else {
			sb.WriteString("\n    [AUTH] access denied — " + r.AuthMsg)
		}
	}

	return sb.String()
}

func formatPathResult(pr PathResult) string {
	switch {
	case pr.IsDir && pr.IsObj:
		return fmt.Sprintf("[DIR+OBJ] /%s/  → %d object(s) + exact object exists", pr.Path, pr.ObjCount)
	case pr.IsDir:
		if pr.ObjCount > 0 {
			return fmt.Sprintf("[DIR] /%s/  → %d object(s)", pr.Path, pr.ObjCount)
		}
		return fmt.Sprintf("[DIR] /%s/  → sub-prefixes found", pr.Path)
	case pr.IsObj:
		return fmt.Sprintf("[OBJ] /%s  → object exists", pr.Path)
	case pr.Denied:
		return fmt.Sprintf("[---] /%s  → 401/403 access denied", pr.Path)
	default:
		return fmt.Sprintf("[ p ] /%s  → not found", pr.Path)
	}
}

func printBanner() {
	fmt.Fprintln(os.Stderr, `
 ______     ______     __     ______   ______     ______    
/\  __ \   /\  ___\   /\ \   /\  ___\ /\  __ \   /\  __ \   
\ \ \/\ \  \ \ \____  \ \ \  \ \  __\ \ \ \/\ \  \ \ \/\ \  
 \ \_____\  \ \_____\  \ \_\  \ \_\    \ \_____\  \ \_____\ 
  \/_____/   \/_____/   \/_/   \/_/     \/_____/   \/_____/ 
                                                            
  Oracle Cloud Infrastructure Object Storage Hunter — bug bounty edition
`)
}
