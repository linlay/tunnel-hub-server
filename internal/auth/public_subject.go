package auth

import (
	"encoding/csv"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
)

var publicSubjectPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

func numericUserID(value string) string {
	id, err := strconv.ParseInt(value, 10, 64)
	if err != nil || id <= 0 || strconv.FormatInt(id, 10) != value {
		return ""
	}
	return value
}

func loadPublicSubjectAliases(path string) (map[string]string, error) {
	if path == "" {
		return nil, nil
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	reader := csv.NewReader(file)
	reader.FieldsPerRecord = 2
	header, err := reader.Read()
	if err != nil || header[0] != "public_sub" || header[1] != "legacy_sub" {
		return nil, fmt.Errorf("invalid official subject alias file header")
	}
	aliases := make(map[string]string)
	legacyIDs := make(map[string]struct{})
	for recordNumber := 2; ; recordNumber++ {
		record, err := reader.Read()
		if err == io.EOF {
			return aliases, nil
		}
		if err != nil {
			return nil, fmt.Errorf("read official subject alias record %d: %w", recordNumber, err)
		}
		publicSubject := record[0]
		legacy, prefixed := strings.CutPrefix(record[1], "user:")
		userID := numericUserID(legacy)
		_, duplicatePublic := aliases[publicSubject]
		_, duplicateLegacy := legacyIDs[userID]
		if !publicSubjectPattern.MatchString(publicSubject) || !prefixed || userID == "" || duplicatePublic || duplicateLegacy {
			return nil, fmt.Errorf("invalid or duplicate official subject alias at record %d", recordNumber)
		}
		aliases[publicSubject] = record[1]
		legacyIDs[userID] = struct{}{}
	}
}
