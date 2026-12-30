package llm

import "testing"

func TestIsCatchAllFolderNameOnlyFlagsLeafCatchAlls(t *testing.T) {
	shouldFlag := []string{
		"기타",
		"생활/생활·기타",
		"개인/미분류",
		"Misc",
		"Work/Other",
		"Personal/unsorted",
		"개인 보관",
	}
	for _, dir := range shouldFlag {
		if !isCatchAllFolderName(dir) {
			t.Errorf("expected %q to be flagged as catch-all", dir)
		}
	}

	shouldNotFlag := []string{
		"생활/금융·주거",
		"생활/건강·의료",
		"생활/결혼",
		"생활/주거·부동산",
		"교육/수업·학생기록",
		"문서/법률·경매",
		"Finance/Statements",
	}
	for _, dir := range shouldNotFlag {
		if isCatchAllFolderName(dir) {
			t.Errorf("expected specific topic folder %q NOT to be flagged as catch-all", dir)
		}
	}
}
