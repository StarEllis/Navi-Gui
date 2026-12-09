package service

import (
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"navi-desktop/model"
)

// MediaPartCandidate 是参与分段判断的一部影片：同一文件夹、同一番号、
// 文件名里带 -1/-2、_1/_2、cd1/cd2、A/B 这类分段标记的，视为同一部片的几段。
type MediaPartCandidate struct {
	ID       string
	Code     string
	FilePath string
}

// MediaPartAssignment 是一部影片的分段结果。Group 为空表示它不是分段片。
type MediaPartAssignment struct {
	Group string
	Order int
}

var (
	// 带关键字的标记可以出现在番号后的任何位置：FSDSS-070-4K-流出-cd1
	partKeywordPattern = regexp.MustCompile(`(?:^|[^a-z0-9])(?:cd|disc|disk|part|pt|dvd)[\s_\-.]*(\d{1,2}|[a-d])(?:$|[^a-z0-9])`)
	// 紧跟番号、用分隔符隔开的数字：-1、_2、-2-4K（4K 里的 4 后面跟字母，不算）
	partNumberPattern = regexp.MustCompile(`^[\s_\-.]+(\d{1,2})(?:$|[^a-z0-9])`)
	// 直接贴在番号上的字母：midd854A.FHD。带分隔符的 -C 是中文字幕标记，不算。
	partLetterPattern = regexp.MustCompile(`^([a-d])(?:$|[^a-z0-9])`)
	// 文件名最后的单个数字：(Caribbean)(101014_977)佳苗るか_2
	partTrailingPattern = regexp.MustCompile(`[\s_\-.](\d)$`)
)

// AssignMediaParts 找出分段片。只认能排成 1..N 的一组（N≥2）；
// 同番号的不同版本（-C、-4K、UC 之类）不会被合并。
func AssignMediaParts(items []MediaPartCandidate) map[string]MediaPartAssignment {
	buckets := make(map[string][]MediaPartCandidate)
	for _, item := range items {
		code := strings.ToUpper(strings.TrimSpace(item.Code))
		if code == "" || strings.TrimSpace(item.FilePath) == "" {
			continue
		}
		key := model.NormalizePathKey(filepath.Dir(item.FilePath)) + "|" + code
		buckets[key] = append(buckets[key], item)
	}

	result := make(map[string]MediaPartAssignment)
	for key, bucket := range buckets {
		if len(bucket) < 2 {
			continue
		}
		byNumber := make(map[int]string)
		var unmarked []string
		duplicate := false
		for _, item := range bucket {
			n := mediaPartNumber(item.FilePath, item.Code)
			if n == 0 {
				unmarked = append(unmarked, item.ID)
				continue
			}
			if _, exists := byNumber[n]; exists {
				duplicate = true
				break
			}
			byNumber[n] = item.ID
		}
		if duplicate || len(byNumber) == 0 {
			continue
		}
		// 没有标记的那个文件只在「缺第 1 段」时补上：FC2-PPV-1560667 + FC2-PPV-1560667_2
		if _, hasFirst := byNumber[1]; !hasFirst && len(unmarked) == 1 {
			byNumber[1] = unmarked[0]
		}
		if len(byNumber) < 2 {
			continue
		}
		numbers := make([]int, 0, len(byNumber))
		for n := range byNumber {
			numbers = append(numbers, n)
		}
		sort.Ints(numbers)
		consecutive := true
		for i, n := range numbers {
			if n != i+1 {
				consecutive = false
				break
			}
		}
		if !consecutive {
			continue
		}
		for _, n := range numbers {
			result[byNumber[n]] = MediaPartAssignment{Group: key, Order: n}
		}
	}
	return result
}

// mediaPartNumber 读出文件名里番号后面的分段序号，没有返回 0。
func mediaPartNumber(filePath, code string) int {
	digits := trailingDigits(code)
	if digits == "" {
		return 0
	}
	name := filepath.Base(filePath)
	stem := strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))

	rest, found := "", false
	for offset := 0; offset+len(digits) <= len(stem); {
		i := strings.Index(stem[offset:], digits)
		if i < 0 {
			break
		}
		end := offset + i + len(digits)
		if end == len(stem) || stem[end] < '0' || stem[end] > '9' {
			rest, found = stem[end:], true
			break
		}
		offset += i + 1
	}
	if !found {
		return 0
	}

	for _, pattern := range []*regexp.Regexp{partKeywordPattern, partNumberPattern, partLetterPattern, partTrailingPattern} {
		if m := pattern.FindStringSubmatch(rest); m != nil {
			return partOrder(m[1])
		}
	}
	return 0
}

func partOrder(value string) int {
	if len(value) == 1 && value[0] >= 'a' && value[0] <= 'd' {
		return int(value[0]-'a') + 1
	}
	n := 0
	for _, r := range value {
		n = n*10 + int(r-'0')
	}
	return n
}

func trailingDigits(code string) string {
	code = strings.TrimSpace(code)
	end := len(code)
	start := end
	for start > 0 && code[start-1] >= '0' && code[start-1] <= '9' {
		start--
	}
	return code[start:end]
}
