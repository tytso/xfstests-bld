package main

import (
	"encoding/xml"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"thunk.org/gce-server/util/server"
)

type xmlProperty struct {
	Name  string `xml:"name,attr"`
	Value string `xml:"value,attr"`
}

type xmlResultEntry struct {
	Message string `xml:"message,attr"`
	Type    string `xml:"type,attr"`
}

type xmlTestCase struct {
	Name      string           `xml:"name,attr"`
	ClassName string           `xml:"classname,attr"`
	Failures  []xmlResultEntry `xml:"failure"`
	Errors    []xmlResultEntry `xml:"error"`
	Skipped   []xmlResultEntry `xml:"skipped"`
}

type xmlTestSuite struct {
	XMLName    xml.Name      `xml:"testsuite"`
	Properties []xmlProperty `xml:"properties>property"`
	TestCases  []xmlTestCase `xml:"testcase"`
}

type xmlTestSuites struct {
	XMLName xml.Name       `xml:"testsuites"`
	Suites  []xmlTestSuite `xml:"testsuite"`
}

type shardResultsInspection struct {
	foundConfigs       map[string]bool
	missingConfigs     []string
	incompleteConfigs  []string
	setupErrors        map[string]string
	totalFailures      int
	hasHardFailure     bool
	hasRuntimeError    bool
	hasTimeoutOrAbort  bool
	hasRealTests       bool
	hasCompletedMarker bool
	shutdownReason     string
	xmlParseErrors     int
}

func assignedConfigs(config string) []string {
	if config == "" {
		return nil
	}
	parts := strings.Split(config, ",")
	configs := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			configs = append(configs, p)
		}
	}
	return configs
}

// isTestRunningStatus reports whether a GCE instance "status" metadata value
// indicates that xfstests has started running tests (as opposed to early boot,
// kexec, config fetch, or disk setup messages from gce-logger).
func isTestRunningStatus(status string) bool {
	fields := strings.Fields(status)
	if len(fields) < 4 || !strings.Contains(fields[1], "/") {
		return false
	}
	if strings.HasSuffix(fields[2], "%") {
		return true
	}
	rest := strings.Join(fields[2:], " ")
	return rest == "already run"
}

// shardPercent computes the 0-100 completion percentage of a shard from its
// assigned comma-separated config list, GCE "status" metadata value, and done
// flag.  When done is true, it always returns 100 regardless of vmStatus.
func shardPercent(config string, vmStatus string, done bool) int {
	if done {
		return 100
	}
	fields := strings.Fields(vmStatus)
	if len(fields) < 4 || !strings.Contains(fields[1], "/") {
		return 0
	}

	configs := assignedConfigs(config)
	n := len(configs)
	idx := -1
	for i, c := range configs {
		if c == fields[1] {
			idx = i
			break
		}
	}
	if idx < 0 || n == 0 {
		idx = 0
		n = 1
	}

	rest := strings.Join(fields[2:], " ")
	if rest == "already run" {
		return (idx + 1) * 100 / n
	}
	if fields[2] == "--%" {
		return idx * 100 / n
	}
	if !strings.HasSuffix(fields[2], "%") {
		return 0
	}
	p, err := strconv.Atoi(strings.TrimSuffix(fields[2], "%"))
	if err != nil {
		return 0
	}
	if p < 0 {
		p = 0
	} else if p > 100 {
		p = 100
	}
	return (idx*100 + p) / n
}

// shardState maps shard lifecycle fields onto a compact state label.
func shardState(vmStatus string, done bool) string {
	if done {
		return "done"
	}
	switch vmStatus {
	case "", "waiting for launch":
		return "pending"
	case "launching":
		return "launching"
	default:
		return "running"
	}
}

// sharderPercent computes the overall 0-100 completion percentage of a sharder
// as the config-weighted mean of its shards' percentages.
func sharderPercent(shards []server.ShardInfo) int {
	if len(shards) == 0 {
		return 0
	}
	weightedSum := 0
	totalWeight := 0
	for _, s := range shards {
		w := len(assignedConfigs(s.Config))
		if w == 0 {
			w = 1
		}
		p := s.Percent
		if p < 0 {
			p = 0
		} else if p > 100 {
			p = 100
		}
		weightedSum += p * w
		totalWeight += w
	}
	if totalWeight == 0 {
		return 0
	}
	return weightedSum / totalWeight
}

func parseResultsXML(path string) ([]xmlTestSuite, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var root struct {
		XMLName xml.Name
	}
	if err := xml.Unmarshal(data, &root); err != nil {
		return nil, err
	}
	switch root.XMLName.Local {
	case "testsuite":
		var suite xmlTestSuite
		if err := xml.Unmarshal(data, &suite); err != nil {
			return nil, err
		}
		return []xmlTestSuite{suite}, nil
	case "testsuites":
		var suites xmlTestSuites
		if err := xml.Unmarshal(data, &suites); err != nil {
			return nil, err
		}
		return suites.Suites, nil
	default:
		return nil, nil
	}
}

func suiteConfigName(suite xmlTestSuite) string {
	var fallback string
	for _, prop := range suite.Properties {
		switch prop.Name {
		case "TESTCFG":
			if v := strings.TrimSpace(prop.Value); v != "" {
				return v
			}
		case "FSTESTCFG":
			v := strings.TrimSpace(prop.Value)
			if v != "" && len(strings.Fields(v)) == 1 {
				fallback = v
			}
		}
	}
	return fallback
}

func inspectShardResults(resultsDir string, assigned []string) shardResultsInspection {
	res := shardResultsInspection{
		foundConfigs: make(map[string]bool),
		setupErrors:  make(map[string]string),
	}

	if b, err := os.ReadFile(filepath.Join(resultsDir, "shutdown_reason")); err == nil {
		res.shutdownReason = strings.TrimSpace(string(b))
	}

	hasFstestCompleted := false
	completedConfigs := make(map[string]bool)
	if b, err := os.ReadFile(filepath.Join(resultsDir, "fstest-completed")); err == nil {
		hasFstestCompleted = true
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line != "" {
				completedConfigs[line] = true
			}
		}
	}

	incompleteByXML := make(map[string]bool)
	_ = filepath.WalkDir(resultsDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		switch d.Name() {
		case "completed":
			if strings.HasPrefix(filepath.Base(filepath.Dir(path)), "results-") {
				if b, rerr := os.ReadFile(path); rerr == nil && len(strings.TrimSpace(string(b))) > 0 {
					res.hasCompletedMarker = true
				}
			}
		case "results.xml":
			suites, perr := parseResultsXML(path)
			if perr != nil {
				res.xmlParseErrors++
				return nil
			}
			for _, suite := range suites {
				cfg := suiteConfigName(suite)
				if cfg != "" {
					res.foundConfigs[cfg] = true
				}
				type tcCounts struct {
					total  int
					failed int
				}
				perTest := make(map[string]tcCounts)
				suiteInterrupted := false
				for _, tc := range suite.TestCases {
					switch tc.Name {
					case "preempted":
						// Preemption is transient infrastructure churn.
					case "timeout", "aborted":
						res.hasRuntimeError = true
						res.hasTimeoutOrAbort = true
						suiteInterrupted = true
					case "setup":
						if len(tc.Errors) > 0 {
							msg := strings.TrimSpace(tc.Errors[0].Message)
							if msg == "" {
								msg = "setup failed"
							}
							key := cfg
							if key == "" {
								key = path
							}
							res.setupErrors[key] = msg
						}
					default:
						res.hasRealTests = true
						c := perTest[tc.Name]
						c.total++
						if len(tc.Failures) > 0 {
							res.totalFailures += len(tc.Failures)
							c.failed++
						}
						perTest[tc.Name] = c
						if len(tc.Errors) > 0 {
							res.hasRuntimeError = true
						}
					}
				}
				for _, c := range perTest {
					if c.failed > 0 && c.failed == c.total {
						res.hasHardFailure = true
					}
				}
				if suiteInterrupted && cfg != "" {
					incompleteByXML[cfg] = true
				}
			}
		}
		return nil
	})

	for _, cfg := range assigned {
		if !res.foundConfigs[cfg] {
			res.missingConfigs = append(res.missingConfigs, cfg)
			continue
		}
		if incompleteByXML[cfg] || (hasFstestCompleted && !completedConfigs[cfg]) || (res.shutdownReason != "" && !hasFstestCompleted) {
			res.incompleteConfigs = append(res.incompleteConfigs, cfg)
		}
	}

	return res
}
