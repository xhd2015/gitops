package git

import (
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"
	"unicode"

	"github.com/xhd2015/gitops/model"
)

func GrepLines(dir string, ref string, options *model.GrepLineOptions) (lines map[string][]int, err error) {
	if ref == "" {
		err = fmt.Errorf("requires ref")
		return
	}
	if options == nil || len(options.Patterns) == 0 {
		err = fmt.Errorf("require patterns")
		return
	}
	// git grep -n  -E  -o -i -e interestRate -e pmt origin/master -- '*.go'
	// NOTE: exit 1 if no match
	// -z --null: output path names seperated with \0, we don't need it
	//            just assume file names are  file
	// --full-name: when running in subdir, print file absolutely
	// -o: only print match part
	// -e PATTERN: next param is pattern
	// -E: posix regex
	// -n: show line number

	// example output:
	//
	// 	origin/master:src/biz/batch_query_items_instalment_info_biz.go:618:InterestRate
	//  origin/master:src/biz/batch_query_items_instalment_info_biz.go:683:InterestRate
	//  origin/master:src/biz/batch_query_items_instalment_info_biz.go:683:InterestRate
	var args []string
	args = append(args, "grep")
	if options.IgnoreCase {
		args = append(args, "-i")
	}
	if options.Posix {
		args = append(args, "-E")
	}
	if options.WordMatch {
		args = append(args, "-w")
	}
	args = append(args, "-o") // only match
	args = append(args, "-n") // line number
	args = append(args, "--full-name")
	patternCnt := 0
	for _, p := range options.Patterns {
		if p != "" {
			patternCnt++
			args = append(args, "-e")
			args = append(args, p)
		}
	}
	if patternCnt == 0 {
		err = fmt.Errorf("require non-empty patterns")
		return
	}

	// Git still parses options in argv form. Never pass the caller's revision
	// directly to grep: resolve it to one verified commit OID first.
	prefix := ""
	if ref != COMMIT_WORKING {
		commit, resolveErr := resolveGrepCommit(dir, ref)
		if resolveErr != nil {
			return nil, resolveErr
		}
		args = append(args, commit)
		prefix = commit + ":"
	}

	args = append(args, "--")
	args = append(args, options.Files...)

	// argv form: ref/patterns never reach a shell. Exit 1 = no matches.
	res, err := RunGitAllowExit(dir, []int{1}, args...)
	if err != nil {
		return nil, err
	}

	outputLines := splitLinesFilterEmpty(res)

	lines = make(map[string][]int)
	for _, line := range outputLines {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		fileLine := line[len(prefix):]
		split := strings.SplitN(fileLine, ":", 3)
		if len(split) < 3 {
			continue
		}
		file := split[0]
		lineNum, _ := strconv.ParseInt(split[1], 10, 64)
		// ignore remaining content

		if file == "" || lineNum <= 0 {
			continue
		}
		lines[file] = append(lines[file], int(lineNum))
	}
	return
}

// resolveGrepCommit keeps both option parsing and output parsing at a strict
// boundary. A syntactically valid ref may contain shell metacharacters, so only
// the verified OID (not the original ref) is passed to the subsequent grep.
func resolveGrepCommit(dir, ref string) (string, error) {
	if ref == "" || strings.HasPrefix(ref, "-") || strings.IndexFunc(ref, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("invalid grep ref %q", ref)
	}
	commit, err := RunGit(dir, "rev-parse", "--verify", "--quiet", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", fmt.Errorf("resolve grep ref %q: %w", ref, err)
	}
	// SHA-1 and SHA-256 repositories return 40 and 64 hex digits respectively.
	// Do not TrimSpace: unexpected extra output must fail closed.
	if len(commit) != 40 && len(commit) != 64 {
		return "", fmt.Errorf("resolve grep ref %q: expected a full commit OID", ref)
	}
	if _, err := hex.DecodeString(commit); err != nil {
		return "", fmt.Errorf("resolve grep ref %q: invalid commit OID", ref)
	}
	return commit, nil
}
