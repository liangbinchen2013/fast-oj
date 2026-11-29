package judge

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Case is one test case with its data already fetched. 判定与回报都按 Ordinal 走，
// 这里没有数据库 id：判机拿到那份 id 也没有能用的地方，它只会多一个枚举别题的把手。
type Case struct {
	Name     string
	Ordinal  int
	IsSample bool
	Score    int
	Input    []byte
	Expected []byte
}

// Task is the work order for one submission.
type Task struct {
	SubmissionID  int64
	PID           string
	Language      string
	Source        string
	TimeLimitMS   int
	MemLimitKB    int
	OutputLimitKB int
	// SPJ 是题目自带、已经编好的判题器命令行；空表示按标准输出与答案宽松比。
	// 命令行而不是路径：解释型判题器要 "<解释器> <源码>" 两段。
	SPJ []string
	// Interactor 是题目自带、已经编好的交互器命令行。交互题由它判定：这时候既不比字节，
	// 也不再跑判题器（两个同时配上会被判机拒绝，见 judgeagent）。
	Interactor []string
	// InputFile/OutputFile 是文件 IO 题的两个文件名。输入文件由判机写进工作目录，
	// 程序跑完后判机读输出文件与答案比较，stdout 不再参与判定。都为空 = stdin/stdout。
	InputFile  string
	OutputFile string
	Cases      []Case
}

type RunRow struct {
	Ordinal  int     `json:"ordinal"`
	CaseName string  `json:"case_name"`
	Verdict  Verdict `json:"verdict"`
	TimeMS   int     `json:"time_ms"`
	MemKB    int     `json:"mem_kb"`
	IsSample bool    `json:"is_sample"`
	// TimeMin and MemMin mark numbers that are lower bounds: the run was killed
	// before it finished, so the views print them with a leading ">".
	TimeMin bool `json:"time_min,omitempty"`
	MemMin  bool `json:"mem_min,omitempty"`
}

type Report struct {
	Verdict    Verdict
	TimeMS     int
	MemKB      int
	TimeMin    bool
	MemMin     bool
	FailedCase string
	Detail     string
	Runs       []RunRow
	Score      int
	TotalScore int
	// Toolchain 是这台判机自报"这次实际用的口径"（"C++14 · O2 关"、"python 3.14"）。
	// 由判机回报而不是服务器按提交时的选择写：选了 c++14 却被一台旧判机按 c++17 编了，
	// 差别只有动手编的那台机器知道。
	Toolchain string
}

// CompileLimits are deliberately loose: a slow link step is not the submitter's
// fault. TimeMS is a wall budget (limit + 50ms slack), so it carries the
// multi-process compiler's startup overhead rather than one CPU bound.
//
// 编译器不是不可信输入，但它**跑的是同一条执行路径**，所以它跟着一起 scrub 环境、一起
// 限进程数、也一起降权（开了沙盒时它本来就在牢房里以那个 uid 跑 g++，这是既成事实）。
// 用 compileLimitsFor 拿那份身份，别把 RunAs 漏掉——漏掉之后"root 判机 + 没沙盒"会在
// 编译这一步撞上拒绝，而拒绝写得像判机坏了。
var CompileLimits = Limits{TimeMS: 120_000, MemKB: 2 << 20, MaxProcs: 16}

// compileLimitsFor 是"这一把要用哪个身份编"的那份 Limits。辅助程序（判题器、交互器）
// 也走它：它们同样是别人写的代码，同样不该以 root 编译。
func compileLimitsFor(drop *DropTo) Limits {
	lim := CompileLimits
	lim.RunAs = drop
	return lim
}

// PrepareDir 建好这一次运行的目录，并在要降权时把它开成可进入的。
//
// setuid 之后的进程必须走得进自己干活的地方，否则每条提交都只会在 `fork/exec` 上撞一句
// permission denied。开沙盒时这一步是 jail.Enter 做的（chroot 之前 chmod 0777）；没沙盒
// 却照样降权时没人做，所以要在这里补上。放宽的只有这一次提交自己那一层，判完就删；再往上
// 的 `-dir` 归部署方负责（容器那份 compose 把它挂在 mode=1777 的 tmpfs 上）。
func PrepareDir(dir string, drop *DropTo) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if drop == nil || Jailed() {
		return nil
	}
	return os.Chmod(dir, 0o777)
}

// maxDetail keeps judge-side text out of the database from growing unbounded.
const maxDetail = 4 << 10

// OutputsMatch compares program output the way an OJ is expected to: trailing
// whitespace on each line and trailing blank lines do not matter.
func OutputsMatch(got, want []byte) bool {
	return normalizeOutput(got) == normalizeOutput(want)
}

func normalizeOutput(body []byte) string {
	body = bytes.TrimRight(body, " \t\r\n")
	if len(body) == 0 {
		return ""
	}
	lines := strings.Split(string(body), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t\r")
	}
	return strings.Join(lines, "\n")
}

// Progress receives each case row as soon as that case has been judged, so the
// caller can publish partial results while the rest is still running.
type Progress func(row RunRow)

// userDirName 是这次提交自己的工作目录，也是选手程序牢房的根。
//
// 判题器、交互器与它们要读的答案文件不能住在这里：它们对选手来说必须是另一个
// chroot，否则一份提交可以直接 fopen("/checker/program")、读 itx2.dat，甚至把
// checker 换成一个 exit 0 的假程序。三个目录分离后，兄弟目录不在选手的根里。
const userDirName = "user"

// userDirOf 返回提交根下属于选手的那一层。
func userDirOf(root string) string { return filepath.Join(root, userDirName) }

// Judge builds and runs one submission over all of its cases. It never talks to
// the network: the caller has already fetched the case data. drop is the uid a
// submission is run as, when the judge has one to give it; onProgress may be nil.
func Judge(task Task, tool Tool, dir string, drop *DropTo, onProgress Progress) Report {
	rep := Report{Verdict: IE, TimeMS: -1, MemKB: -1, Toolchain: tool.ToolchainLabel()}
	if len(task.Cases) == 0 {
		rep.Detail = "problem " + task.PID + " has no test cases"
		return rep
	}
	if err := ValidateIOFiles(task.InputFile, task.OutputFile); err != nil {
		rep.Detail = "problem IO: " + err.Error()
		return rep
	}
	if task.InputFile != "" && len(task.Interactor) > 0 {
		rep.Detail = "problem IO: 文件 IO 与交互题不能同时使用"
		return rep
	}
	if err := PrepareDir(dir, drop); err != nil {
		rep.Detail = "workdir: " + err.Error()
		return rep
	}
	// 选手的根与 checker/interactor 的根是三个兄弟目录；dir 只是本次提交的容器，
	// 不直接交给任何一侧的 chroot。
	userDir := userDirOf(dir)
	if err := PrepareDir(userDir, drop); err != nil {
		rep.Detail = "workdir: " + err.Error()
		return rep
	}

	source := filepath.Join(userDir, tool.SourceFile)
	if err := writeRunFile(source, []byte(task.Source)); err != nil {
		rep.Detail = "write source: " + err.Error()
		return rep
	}
	// 解释型语言自带的那份护栏要在学生代码之前落到同一个目录里：Run 里按 {dir} 引用它。
	if err := writeSupport(tool, userDir); err != nil {
		rep.Verdict, rep.Detail = IE, err.Error()
		return rep
	}

	if tool.Compiles() {
		// 页面上的“C++17 · O2 开”必须就是真正用的那一条命令行；源码里的
		// #pragma GCC optimize/target 会把它改掉，先在这里拒掉。
		if line, text := forbiddenCompileDirective(task.Source); line > 0 {
			rep.Verdict = CE
			rep.Detail = compilePolicyError(line, text, rep.Toolchain)
			rep.FailedCase = "compile"
			return rep
		}
		build := Run(tool.CompileArgs(userDir), userDir, nil, compileLimitsFor(drop))
		if build.Exit != 0 {
			rep.Verdict = CE
			rep.Detail = clipText(string(build.Stderr), maxDetail)
			rep.FailedCase = "compile"
			return rep
		}
		if build.Verdict == TLE {
			rep.Verdict = IE
			rep.Detail = "compiler timed out"
			return rep
		}
		if build.Verdict == IE {
			// 编译器找不到时 Run 是提前返回的，Exit 仍然是 0：只盯 Exit 会把"这台判机
			// 没有 g++"当成"编译成功"，然后去跑一个根本没生成的二进制，最后交出一条
			// detail 全空的 IE，真正的原因死在这一步。判机故障必须自己说清自己。
			rep.Verdict = IE
			rep.Detail = clipText(orText(build.Note, "编译步骤失败了，但没有给出原因"), maxDetail)
			rep.FailedCase = "compile"
			return rep
		}
	}

	runLimits := Limits{TimeMS: task.TimeLimitMS, MemKB: task.MemLimitKB,
		OutputBytes: outputLimitBytes(task.OutputLimitKB), RunAs: drop}
	argv := tool.RunArgs(userDir)
	if !tool.Compiles() && !strings.Contains(strings.Join(tool.Run, " "), "{src}") {
		// 解释器把源码接在命令行末尾；Run 里已经写了 {src} 的（Python 要在源码之前
		// 先上护栏）就不再追加，否则同一份 main.py 会被交给解释器两遍。
		argv = append(argv, source)
	}

	worst := AC
	firstFailure := -1
	for _, tc := range task.Cases {
		var ex Execution
		v := AC
		// note 是"这次为什么算这个判定"的那句话：普通题是首个不同的那一行，SPJ 题是
		// 判题器自己打印的评语，交互题是交互器打印的评语。
		note := ""
		switch {
		case len(task.Interactor) > 0:
			// 交互题：选手的 stdin/stdout 接到交互器上，判定由交互器的退出码给出。
			// 交互器的根是它自己的兄弟目录，选手看不到 itx0/1/2.dat。
			duo := runInteractive(task.Interactor, argv, userDir, filepath.Join(dir, AuxInteractor), tc, runLimits)
			ex = duo.User
			// 用时按两侧之和报（口径与判定一致），内存仍报选手那一份——交互器占多少不是
			// 学生的错。
			ex.TimeMS, ex.TimeMin = duo.TimeMS, duo.User.TimeMin || duo.Interactor.TimeMin
			v, note = verdictForDuo(duo)
		default:
			stdin := tc.Input
			if task.InputFile != "" {
				// 文件 IO 题：输入落成题目指定的文件，程序不该再从 stdin 读。
				if err := writeRunFile(filepath.Join(userDir, task.InputFile), tc.Input); err != nil {
					rep.Verdict = IE
					rep.Detail = "写输入文件 " + task.InputFile + ": " + err.Error()
					return rep
				}
				// 上一组用例可能留下同名输出（同一目录连续跑）；先清掉，免得把旧答案
				// 当成这一组的输出。RemoveAll 对符号链接只删链接本身。
				if err := os.RemoveAll(filepath.Join(userDir, task.OutputFile)); err != nil {
					rep.Verdict = IE
					rep.Detail = "清理输出文件 " + task.OutputFile + ": " + err.Error()
					return rep
				}
				stdin = nil
			}
			ex = Run(argv, userDir, stdin, runLimits)
			v = ex.Verdict
			out := ex.Stdout
			if v == AC && task.OutputFile != "" {
				body, tooBig, err := readCaseOutput(userDir, task.OutputFile, outputLimitBytes(task.OutputLimitKB))
				switch {
				case errors.Is(err, os.ErrNotExist):
					v, note = WA, "程序没有生成输出文件 "+task.OutputFile
				case err != nil:
					v, note = WA, "读取输出文件 "+task.OutputFile+" 失败: "+err.Error()
				case tooBig:
					v, note = WA, "输出文件超过 "+strconv.Itoa(outputLimitBytes(task.OutputLimitKB))+" 字节"
				default:
					out = body
				}
			}
			if v == AC {
				switch {
				case len(task.SPJ) > 0:
					// 判题器要读的输入/输出/答案只落在 checker 自己的根里；选手的根里只有
					// 它自己的源码与二进制。文件 IO 题的输出已经读到内存，交给判题器当
					// 选手输出，两个根依旧分开。
					v, note = checkWithSPJ(task.SPJ, filepath.Join(dir, AuxChecker), tc, out, drop)
				case !OutputsMatch(out, tc.Expected):
					v, note = WA, diffExcerpt(out, tc.Expected)
				}
			}
		}
		row := RunRow{Ordinal: tc.Ordinal, CaseName: tc.Name, Verdict: v,
			TimeMS: ex.TimeMS, MemKB: ex.MemKB, IsSample: tc.IsSample,
			TimeMin: ex.TimeMin, MemMin: ex.MemMin}
		rep.Runs = append(rep.Runs, row)
		if onProgress != nil {
			onProgress(row)
		}

		// The headline numbers are the worst across cases, and they inherit that
		// case's lower-bound flag: a max taken from a killed run is itself a bound.
		if ex.TimeMS > rep.TimeMS {
			rep.TimeMS, rep.TimeMin = ex.TimeMS, ex.TimeMin
		}
		if ex.MemKB > rep.MemKB {
			rep.MemKB, rep.MemMin = ex.MemKB, ex.MemMin
		}
		if v == AC {
			if !tc.IsSample {
				rep.Score += tc.Score
			}
			continue
		}
		if firstFailure < 0 {
			firstFailure = len(rep.Runs) - 1
			rep.FailedCase = tc.Name
			rep.Detail = clipText(failureDetail(v, note, ex), maxDetail)
		}
		if severity(v) > severity(worst) {
			worst = v
		}
	}
	for _, tc := range task.Cases {
		if !tc.IsSample {
			rep.TotalScore += tc.Score
		}
	}

	switch {
	case firstFailure < 0:
		rep.Verdict = AC
	case worst == AC:
		rep.Verdict = WA
	default:
		rep.Verdict = worst
	}
	return rep
}

// readCaseOutput 读文件 IO 题的输出。它只认普通文件：一个 fifo 或设备文件能让
// 判定这一步永远读下去，而程序已经退出，那会把整台判机钉死在一道题上。
// 超过这道题自己的上限的输出已经不可能与答案相同，按 WA 处理，读也只读这么一点。
func readCaseOutput(dir, name string, limit int) (body []byte, tooBig bool, err error) {
	path := filepath.Join(dir, name)
	info, err := os.Lstat(path)
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() {
		return nil, false, errors.New("不是普通文件")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	if limit <= 0 {
		limit = MaxOutput
	}
	body, err = io.ReadAll(io.LimitReader(f, int64(limit)+1))
	if err != nil {
		return nil, false, err
	}
	if len(body) > limit {
		return body[:limit], true, nil
	}
	return body, false, nil
}

// failureDetail is what the first failing case gets to say. stderr is the program's
// own output and may contain the hidden input it just read, so it is used only for
// failures the judge could not otherwise explain. RE and MLE always get a note
// built from the signal/exit code or the limit instead — a contestant must not be
// able to print stdin to stderr and read the test data back on the detail page.
func failureDetail(v Verdict, note string, ex Execution) string {
	if note != "" {
		return note
	}
	if v == RE {
		// Python 护栏的拒绝理由只写在 stderr 里（一行"判机不允许…"）。它比
		// "exit status 1" 有用，也只挑这一句，不整段回显。
		if g := guardExcerpt(ex.Stderr); g != "" {
			return g
		}
	}
	if n := strings.TrimSpace(ex.Note); n != "" {
		return n
	}
	switch v {
	case RE:
		return "程序异常退出（退出码 " + strconv.Itoa(ex.Exit) + "）"
	case MLE:
		return "内存超限"
	}
	return strings.TrimSpace(string(ex.Stderr))
}

// guardExcerpt is the one stderr line the judge is willing to repeat for an RE:
// the Python guard's refusal. Anything else in stderr is the program's own output.
func guardExcerpt(stderr []byte) string {
	for _, line := range strings.Split(string(stderr), "\n") {
		line = strings.TrimSpace(line)
		if strings.Contains(line, "判机不允许") {
			return clipText(line, 200)
		}
	}
	return ""
}

// severity orders verdicts so the most informative one wins when several cases
// fail for different reasons.
func severity(v Verdict) int {
	switch v {
	case AC:
		return 0
	case WA:
		return 1
	case RE:
		return 2
	case MLE:
		return 3
	case TLE:
		return 4
	case CE:
		return 5
	default:
		return 6
	}
}

func diffExcerpt(got, want []byte) string {
	g := normalizeOutput(got)
	w := normalizeOutput(want)
	gl, wl := strings.Split(g, "\n"), strings.Split(w, "\n")
	for i := 0; i < len(gl) && i < len(wl); i++ {
		if gl[i] != wl[i] {
			return "line " + strconv.Itoa(i+1) + ": got [" + clipText(gl[i], 200) + "] want [" + clipText(wl[i], 200) + "]"
		}
	}
	if len(gl) != len(wl) {
		return "line count: got " + strconv.Itoa(len(gl)) + " want " + strconv.Itoa(len(wl))
	}
	return "output differs"
}

// orText keeps a failure from reporting itself as nothing.
func orText(primary, fallback string) string {
	if strings.TrimSpace(primary) == "" {
		return fallback
	}
	return primary
}

func clipText(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "\n[... clipped]"
}
