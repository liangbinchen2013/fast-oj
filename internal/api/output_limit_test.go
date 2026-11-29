package api

import (
	"net/http"
	"strings"
	"testing"
)

func TestProblemOutputLimitFormPageAndClaim(t *testing.T) {
	h := newHarness(t)
	student := h.signIn("outlim_stu")

	values := problemValues("POUT1", "大输出题")
	values.Set("output_kb", "4096")
	if code, body := h.createProblem(values); code != http.StatusOK {
		t.Fatalf("建题 = %d：\n%s", code, short(body))
	}
	// 题面在非默认值时才摆出「输出上限」，默认题不受影响。
	if _, page := h.htmlGet("/problems/POUT1", ""); !strings.Contains(page, "输出上限") ||
		!strings.Contains(page, "4.00M") {
		t.Fatalf("题面没有输出上限：\n%s", short(page))
	}
	if _, edit := h.get("/problems/POUT1/edit", h.adminToken()); !strings.Contains(edit, `name="output_kb"`) ||
		!strings.Contains(edit, `value="4096"`) {
		t.Fatalf("编辑页没带回输出上限：\n%s", short(edit))
	}
	// 新建页给默认值。
	if _, form := h.get("/problems/new", h.adminToken()); !strings.Contains(form, `name="output_kb"`) ||
		!strings.Contains(form, `value="1024"`) {
		t.Fatalf("新建页没有默认输出上限：\n%s", short(form))
	}

	// 越界值当面拒绝，不落库。
	bad := problemValues("POUT_BAD", "坏上限")
	bad.Set("output_kb", "20000")
	if code, body := h.createProblem(bad); code != http.StatusBadRequest ||
		!strings.Contains(body, "最大输出要 1..16384 KB") {
		t.Fatalf("越界输出上限 = %d：\n%s", code, short(body))
	}

	// 派单：老判机不认识这个字段，非默认上限的工单必须等会它的机器。
	h.uploadCases("POUT1")
	if code, body := h.submitCode(student, "POUT1", "cpp", "int main(){}"); code != http.StatusOK {
		t.Fatalf("提交 = %d：\n%s", code, short(body))
	}
	legacy := []string{"options", "checker", "interactor", "file_io"}
	if code, body := h.json(http.MethodPost, "/judge/claim", h.judge,
		claimBody("box-no-output-limit", legacy)); code != http.StatusNotFound {
		t.Fatalf("老判机领到了自定义输出上限的工单 = %d：\n%s", code, short(body))
	}
	task := h.claimTask(t, "box-output-limit")
	if task.PID != "POUT1" || task.OutputLimitKB != 4096 {
		t.Fatalf("工单没带输出上限：%+v", task)
	}
}