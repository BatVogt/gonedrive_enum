package main

import (
	"bufio"
	"crypto/tls"
	"encoding/xml"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const banner = `
*********************************************************************************************************

                                         ██████               ███
                                        ░░████               ░░░
   ██████    █████████     ███████    ████████   █████████   ████   █████  █████   ███████
  ███░░███  ░░███░░░███   ███░░░███  ███░░░███  ░░███░░░███ ░░███  ░░███  ░░███   ███░░░███
 ░███  ░███  ░███  ░███  ░████████  ░███ ░░███   ░███  ░░░   ░███   ░███   ░███  ░████████
 ░███  ░███  ░███  ░███  ░███░░░░   ░███ ░░███   ░███        ░███   ░░███  ███   ░███░░░
 ░░██████    ████  █████ ░░███████  ░░█████████  ██████      █████   ░░██████    ░░███████
  ░░░░░░    ░░░░  ░░░░░   ░░░░░░░    ░░░░░░░░░  ░░░░░░      ░░░░░     ░░░░░░      ░░░░░░░

   ██████  ████████   █████ ████ █████████████      +-------------------------------------------------+
  ███░░███░░███░░███ ░░███ ░███ ░░███░░███░░███     |               OneDrive Enumerator               |
 ░███████  ░███ ░███  ░███ ░███  ░███ ░███ ░███     |           Go rewrite - fast & simple             |
 ░███░░░   ░███ ░███  ░███ ░███  ░███ ░███ ░███     |                                                 |
 ░░██████  ████ █████ ░░████████ █████░███ █████    |  https://github.com/nyxgeek/onedrive_user_enum  |
  ░░░░░░  ░░░░ ░░░░░   ░░░░░░░░ ░░░░░ ░░░ ░░░░░     +-------------------------------------------------+

*********************************************************************************************************`

var (
	validCount   atomic.Int64
	errorCount   atomic.Int64
	currentCount atomic.Int64
	totalCount   int64
	urlPrefix    string // precomputed: https://{tenant}-my.{endpoint}/personal/
	urlSuffix    string // precomputed: _{safeDomain}/
	sleepOn429   time.Duration
	rateLimitMu  sync.Mutex
)

func main() {
	domain := flag.String("d", "", "target domain name (required)")
	tenant := flag.String("t", "", "tenant name (auto-detected if omitted)")
	username := flag.String("u", "", "single username to check")
	userfile := flag.String("U", "", "file or directory containing username wordlists")
	threads := flag.Int("T", 150, "number of concurrent workers")
	appendStr := flag.String("a", "", "string to append to each username")
	environment := flag.String("e", "commercial", "environment: commercial, chinese, gov")
	verbose := flag.Bool("v", false, "verbose output")
	timeout := flag.Int("timeout", 8, "HTTP request timeout in seconds")
	sleepSecs := flag.Int("S", 300, "seconds to sleep when a 429 (rate limit) is received")
	flag.Parse()

	sleepOn429 = time.Duration(*sleepSecs) * time.Second

	fmt.Println(banner)

	if *domain == "" {
		fmt.Println("ERROR: -d domain is required")
		flag.Usage()
		os.Exit(1)
	}
	*domain = strings.ToLower(strings.TrimSpace(*domain))

	endpoint := "sharepoint.com"
	switch *environment {
	case "chinese":
		endpoint = "sharepoint.cn"
	case "gov":
		endpoint = "sharepoint.us"
	}

	tenantName := strings.ToLower(strings.TrimSpace(*tenant))
	if tenantName == "" {
		fmt.Println("\nINFO: No tenant specified. Beginning automatic lookup...")
		var err error
		tenantName, err = lookupTenant(*domain, *verbose)
		if err != nil {
			fmt.Printf("ERROR: %v\n", err)
			os.Exit(1)
		}
	}

	safeDomain := strings.ReplaceAll(*domain, ".", "_")

	// Test connectivity
	if !testConnect(tenantName, safeDomain, endpoint, *timeout) {
		fmt.Println("ERROR: Tenant does not exist or is unreachable. Use -t to specify tenant.")
		os.Exit(1)
	}
	fmt.Printf("INFO: Connection to https://%s-my.%s successful\n\n", tenantName, endpoint)

	// Pre-compute URL parts to avoid allocations in hot path
	urlPrefix = fmt.Sprintf("https://%s-my.%s/personal/", tenantName, endpoint)
	urlSuffix = "_" + safeDomain + "/"

	dialer := &net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
	}
	tlsConfig := &tls.Config{
		InsecureSkipVerify:     true,
		SessionTicketsDisabled: false,
	}
	client := &http.Client{
		Timeout: time.Duration(*timeout) * time.Second,
		Transport: &http.Transport{
			DialContext:           dialer.DialContext,
			TLSClientConfig:       tlsConfig,
			MaxIdleConns:          *threads * 2,
			MaxIdleConnsPerHost:   *threads * 2,
			MaxConnsPerHost:       *threads * 2,
			IdleConnTimeout:       90 * time.Second,
			DisableKeepAlives:     false,
			DisableCompression:    true,
			ResponseHeaderTimeout: time.Duration(*timeout) * time.Second,
			ForceAttemptHTTP2:     true,
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	now := time.Now().Format("20060102")
	outputFile := fmt.Sprintf("emails_%s_%s.txt", *domain, now)

	if *username != "" {
		// Single user mode
		totalCount = 1
		safeUser := strings.ReplaceAll(*username, ".", "_") + *appendStr
		outF, _ := os.OpenFile(outputFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
		outWriter := bufio.NewWriter(outF)
		checkURL(client, safeUser, *username, *domain, *verbose, outWriter)
		outWriter.Flush()
		outF.Close()
	} else if *userfile != "" {
		info, err := os.Stat(*userfile)
		if err != nil {
			fmt.Printf("ERROR: %s does not exist\n", *userfile)
			os.Exit(1)
		}
		if info.IsDir() {
			entries, _ := os.ReadDir(*userfile)
			for i, entry := range entries {
				if entry.IsDir() {
					continue
				}
				path := filepath.Join(*userfile, entry.Name())
				fmt.Printf("\nRunning with user list %d of %d: %s\n", i+1, len(entries), path)
				processFile(client, path, tenantName, safeDomain, *domain, endpoint, *appendStr, *threads, *verbose, outputFile)
			}
		} else {
			processFile(client, *userfile, tenantName, safeDomain, *domain, endpoint, *appendStr, *threads, *verbose, outputFile)
		}
	} else {
		fmt.Println("ERROR: Specify -u (username) or -U (userfile/directory)")
		flag.Usage()
		os.Exit(1)
	}

	fmt.Printf("\n\nDone. %d valid users found.\n", validCount.Load())
}

func processFile(client *http.Client, path, tenantName, safeDomain, domain, endpoint, appendStr string, workers int, verbose bool, outputFile string) {
	f, err := os.Open(path)
	if err != nil {
		fmt.Printf("ERROR: Cannot open %s: %v\n", path, err)
		return
	}
	defer f.Close()

	// Read all lines
	var lines []string
	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line != "" {
			lines = append(lines, line)
		}
	}
	totalCount = int64(len(lines))
	currentCount.Store(0)
	validCount.Store(0)
	errorCount.Store(0)
	fmt.Printf("Enumerating %d usernames against %sUSER%s\n", totalCount, urlPrefix, urlSuffix)
	fmt.Println(strings.Repeat("-", 100))

	// Open output file once
	outF, err := os.OpenFile(outputFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		fmt.Printf("ERROR: Cannot open output file %s: %v\n", outputFile, err)
		return
	}
	outWriter := bufio.NewWriter(outF)

	work := make(chan string, workers*4)
	var wg sync.WaitGroup

	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for user := range work {
				safeUser := strings.ReplaceAll(user, ".", "_")
				if idx := strings.Index(safeUser, "@"); idx != -1 {
					safeUser = safeUser[:idx]
				}
				safeUser += appendStr
				checkURL(client, safeUser, user, domain, verbose, outWriter)
			}
		}()
	}

	for _, line := range lines {
		work <- line
	}
	close(work)
	wg.Wait()

	writeMu.Lock()
	outWriter.Flush()
	writeMu.Unlock()
	outF.Close()

	fmt.Printf("\n\nEnumeration complete: %d tested, %d valid, %d errors\n",
		currentCount.Load(), validCount.Load(), errorCount.Load())
}

var writeMu sync.Mutex

func checkURL(client *http.Client, safeUser, origUser, domain string, verbose bool, outWriter *bufio.Writer) {
	// Build URL by concatenation (no fmt.Sprintf in hot path)
	url := urlPrefix + safeUser + urlSuffix

	req, err := http.NewRequest("HEAD", url, nil)
	if err != nil {
		errorCount.Add(1)
		currentCount.Add(1)
		return
	}
	// Disable accept-encoding to avoid server sending body data
	req.Header.Set("Accept-Encoding", "identity")

	resp, err := client.Do(req)
	if err != nil {
		errorCount.Add(1)
		if verbose {
			fmt.Printf("[!] ERROR: %v\n", err)
		}
		currentCount.Add(1)
		return
	}
	// Drain and close body to allow connection reuse
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	code := resp.StatusCode

	switch {
	case code == 404:
		if verbose {
			email := buildEmail(origUser, domain)
			fmt.Printf("[-] [%d] INVALID  %s\n", code, email)
		}
	case code == 401 || code == 403:
		email := buildEmail(origUser, domain)
		validCount.Add(1)
		fmt.Printf("[+] [%d] VALID    %s\n", code, email)
		writeMu.Lock()
		outWriter.WriteString(email)
		outWriter.WriteByte('\n')
		writeMu.Unlock()
	case code == 429:
		// Rate limited — serialize all goroutines behind one sleep
		rateLimitMu.Lock()
		fmt.Printf("\n[!] 429 Rate Limited. Sleeping %v...\n", sleepOn429)
		time.Sleep(sleepOn429)
		rateLimitMu.Unlock()
		// Retry this request
		checkURL(client, safeUser, origUser, domain, verbose, outWriter)
		return // don't double-count
	case code == 200 || code == 301 || code == 302:
		email := buildEmail(origUser, domain)
		fmt.Printf("[?] [%d] WEIRD    %s\n", code, email)
	default:
		email := buildEmail(origUser, domain)
		fmt.Printf("[?] [%d] UNKNOWN  %s\n", code, email)
		errorCount.Add(1)
	}

	cur := currentCount.Add(1)
	if cur%50 == 0 {
		printProgress()
	}
}

func buildEmail(origUser, domain string) string {
	if strings.Contains(origUser, "@") {
		return origUser
	}
	return strings.ReplaceAll(origUser, "_", ".") + "@" + domain
}

func printProgress() {
	fmt.Printf("\r        %d / %d tested,  %d valid,  %d errors        \r",
		currentCount.Load(), totalCount, validCount.Load(), errorCount.Load())
}

func testConnect(tenantName, safeDomain, endpoint string, timeout int) bool {
	url := fmt.Sprintf("https://%s-my.%s/personal/TESTUSER_%s/", tenantName, endpoint, safeDomain)
	client := &http.Client{
		Timeout: time.Duration(timeout) * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		},
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := client.Head(url)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode != 0
}

// --- Tenant auto-discovery ---

type AutodiscoverEnvelope struct {
	XMLName xml.Name `xml:"Envelope"`
	Body    struct {
		Response struct {
			Domains struct {
				Domain []string `xml:"Domain"`
			} `xml:"Domains"`
		} `xml:"GetFederationInformationResponseMessage>Response"`
	} `xml:"Body"`
}

func lookupTenant(domain string, verbose bool) (string, error) {
	soapBody := fmt.Sprintf(`<?xml version="1.0" encoding="utf-8"?><soap:Envelope xmlns:exm="http://schemas.microsoft.com/exchange/services/2006/messages" xmlns:ext="http://schemas.microsoft.com/exchange/services/2006/types" xmlns:a="http://www.w3.org/2005/08/addressing" xmlns:soap="http://schemas.xmlsoap.org/soap/envelope/" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xmlns:xsd="http://www.w3.org/2001/XMLSchema"><soap:Header><a:Action soap:mustUnderstand="1">http://schemas.microsoft.com/exchange/2010/Autodiscover/Autodiscover/GetFederationInformation</a:Action><a:To soap:mustUnderstand="1">https://autodiscover-s.outlook.com/autodiscover/autodiscover.svc</a:To><a:ReplyTo><a:Address>http://www.w3.org/2005/08/addressing/anonymous</a:Address></a:ReplyTo></soap:Header><soap:Body><GetFederationInformationRequestMessage xmlns="http://schemas.microsoft.com/exchange/2010/Autodiscover"><Request><Domain>%s</Domain></Request></GetFederationInformationRequestMessage></soap:Body></soap:Envelope>`, domain)

	req, _ := http.NewRequest("POST", "https://autodiscover-s.outlook.com/autodiscover/autodiscover.svc", strings.NewReader(soapBody))
	req.Header.Set("Content-Type", "text/xml; charset=utf-8")
	req.Header.Set("SOAPAction", `"http://schemas.microsoft.com/exchange/2010/Autodiscover/Autodiscover/GetFederationInformation"`)
	req.Header.Set("User-Agent", "AutodiscoverClient")

	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("autodiscover request failed: %w", err)
	}
	defer resp.Body.Close()

	body, _ := io.ReadAll(resp.Body)
	var envelope AutodiscoverEnvelope
	if err := xml.Unmarshal(body, &envelope); err != nil {
		return "", fmt.Errorf("failed to parse autodiscover response: %w", err)
	}

	domains := envelope.Body.Response.Domains.Domain

	var tenants, mailTenants []string
	for _, d := range domains {
		dl := strings.ToLower(d)
		if strings.HasSuffix(dl, ".mail.onmicrosoft.com") {
			mailTenants = append(mailTenants, strings.TrimSuffix(dl, ".mail.onmicrosoft.com"))
		} else if strings.HasSuffix(dl, ".onmicrosoft.com") {
			tenants = append(tenants, strings.TrimSuffix(dl, ".onmicrosoft.com"))
		}
	}

	if len(tenants) == 0 {
		return "", fmt.Errorf("no tenants found for domain %s", domain)
	}

	fmt.Println("\nTenants identified:")
	fmt.Println("---------------------")
	for _, t := range tenants {
		fmt.Println(t)
	}

	// Check which tenants have OneDrive
	var onedriveTenants []string
	for _, t := range tenants {
		host := fmt.Sprintf("%s-my.sharepoint.com", t)
		if _, err := net.LookupHost(host); err == nil {
			onedriveTenants = append(onedriveTenants, t)
		}
	}

	if len(onedriveTenants) == 0 {
		return "", fmt.Errorf("no OneDrive hosts found")
	}

	fmt.Println("\nOneDrive hosts found:")
	fmt.Println("---------------------")
	for _, t := range onedriveTenants {
		fmt.Printf("%s-my.sharepoint.com\n", t)
	}
	fmt.Println()

	if len(onedriveTenants) == 1 {
		return onedriveTenants[0], nil
	}

	// Try to match with mail record
	for _, od := range onedriveTenants {
		for _, m := range mailTenants {
			if od == m {
				if verbose {
					fmt.Printf("INFO: Matched mail record: %s\n", od)
				}
				return od, nil
			}
		}
	}

	// Fall back to first
	fmt.Println("WARN: Could not reliably determine primary tenant. Using first match. Use -t to override.")
	return onedriveTenants[0], nil
}
