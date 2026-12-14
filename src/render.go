package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

//go:embed template.html
var templateHTML string

//go:embed assets/echarts.min.js
var echartsJS []byte

// ensureAssets 图表库随程序内置一份，assets 被误删也能自动恢复
func ensureAssets() {
	p := filepath.Join(root, "assets", "echarts.min.js")
	if st, err := os.Stat(p); err == nil && st.Size() > 500000 {
		return
	}
	os.MkdirAll(filepath.Dir(p), 0755)
	if err := os.WriteFile(p, echartsJS, 0644); err == nil {
		logf("已释放图表库 assets/echarts.min.js")
	}
}

type Series struct {
	Name     string     `json:"name"`
	Market   string     `json:"market"`
	Grade    string     `json:"grade"`
	Role     string     `json:"role"`
	Comm     string     `json:"comm"`
	Kind     string     `json:"kind"`
	Unit     string     `json:"unit"`
	Currency string     `json:"currency"`
	Dates    []string   `json:"dates"`
	USD      []*float64 `json:"usd"`
	Native   []*float64 `json:"native"`
	Status   []string   `json:"status"`
	Notes    []string   `json:"notes"`
}

func num(s string) *float64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return nil
	}
	return &v
}

func fmtNum(v *float64, digits int) string {
	if v == nil {
		return "—"
	}
	s := strconv.FormatFloat(*v, 'f', digits, 64)
	neg := strings.HasPrefix(s, "-")
	if neg {
		s = s[1:]
	}
	intPart := s
	frac := ""
	if i := strings.Index(s, "."); i >= 0 {
		intPart, frac = s[:i], s[i:]
	}
	var b strings.Builder
	for i, ch := range intPart {
		if i > 0 && (len(intPart)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(ch)
	}
	out := b.String() + frac
	if neg {
		out = "-" + out
	}
	return out
}

func buildSeries(rows []Row, cfg *Config) map[string]*Series {
	out := map[string]*Series{}
	order := []string{}
	for _, s := range cfg.Sources {
		out[s.Key] = &Series{Name: s.Name, Market: s.Market, Grade: s.Grade,
			Role: s.Role, Comm: s.Commodity, Kind: s.Kind, Unit: s.Unit, Currency: s.Currency}
		order = append(order, s.Key)
	}
	type cell struct {
		u, p *float64
		st   string
		n    string
		ok   bool
	}
	pts := map[string]map[string]cell{}
	for _, r := range rows {
		if _, exist := out[r.Key]; !exist {
			continue
		}
		u, p := num(r.PriceUSD), num(r.Price)
		if u == nil && p == nil && r.Status != "need_review" {
			continue
		}
		if pts[r.Key] == nil {
			pts[r.Key] = map[string]cell{}
		}
		prev, has := pts[r.Key][r.Date]
		if !has || r.Status == "ok" {
			pts[r.Key][r.Date] = cell{u, p, r.Status, r.Note, true}
		} else {
			_ = prev
		}
	}
	for k, m := range pts {
		ds := make([]string, 0, len(m))
		for d := range m {
			ds = append(ds, d)
		}
		sort.Strings(ds)
		s := out[k]
		for _, d := range ds {
			c := m[d]
			s.Dates = append(s.Dates, d)
			s.USD = append(s.USD, c.u)
			s.Native = append(s.Native, c.p)
			s.Status = append(s.Status, c.st)
			s.Notes = append(s.Notes, c.n)
		}
	}
	_ = order
	applyDerived(out, cfg)
	return out
}

// applyDerived 按 formula 生成派生序列（目前只支持 "A - B" 这种两两相减）
// 价差是判断"该不该买"的核心指标，但它不该每天写进 CSV：源价格补录或修正后，
// 派生值会跟着变，落库反而容易和源数据对不上。
func applyDerived(series map[string]*Series, cfg *Config) {
	for _, sc := range cfg.Sources {
		if sc.Kind != "derived" || sc.Formula == "" {
			continue
		}
		parts := strings.SplitN(sc.Formula, "-", 2)
		if len(parts) != 2 {
			continue
		}
		a, b := series[strings.TrimSpace(parts[0])], series[strings.TrimSpace(parts[1])]
		if a == nil || b == nil {
			continue
		}
		bm := map[string]float64{}
		bmUSD := map[string]float64{}
		for i, d := range b.Dates {
			if b.Native[i] != nil {
				bm[d] = *b.Native[i]
			}
			if i < len(b.USD) && b.USD[i] != nil {
				bmUSD[d] = *b.USD[i]
			}
		}
		dst := series[sc.Key]
		for i, d := range a.Dates {
			if a.Native[i] == nil {
				continue
			}
			bv, ok := bm[d]
			if !ok {
				continue
			}
			v := *a.Native[i] - bv
			vv := v
			// 美元档价差直接由两条已折算序列相减，不再单独乘一次汇率
			var usdPtr *float64
			if i < len(a.USD) && a.USD[i] != nil {
				if uv, ok := bmUSD[d]; ok {
					u := *a.USD[i] - uv
					usdPtr = &u
				}
			}
			dst.Dates = append(dst.Dates, d)
			dst.Native = append(dst.Native, &vv)
			dst.USD = append(dst.USD, usdPtr)
			dst.Status = append(dst.Status, "ok")
			dst.Notes = append(dst.Notes, "派生 · "+a.Name+" − "+b.Name)
		}
	}
}

// unitDisp 把 "USD/t" 这类英文单位统一成中文写法，避免同页出现 USD/t 与 USD/吨 两种写法
func unitDisp(u string) string {
	return strings.Replace(u, "/t", "/吨", 1)
}

func buildTable(series map[string]*Series, cfg *Config) string {
	var sb strings.Builder
	today := nowCST()
	groups := []struct {
		title string
		olive bool
	}{
		{"小麦 · 软麦与杜兰麦", false},
		{"橄榄油 · 产地价 / 出口价 / 到岸价（USD/吨，原币并列）", true},
	}
	for _, g := range groups {
		has := false
		for _, s := range cfg.Sources {
			if s.IsOlive() == g.olive {
				has = true
				break
			}
		}
		if !has {
			continue
		}
		sb.WriteString(fmt.Sprintf("<tr class='grp'><td colspan='7'>%s</td></tr>\n", g.title))
		for _, s := range cfg.Sources {
			if s.IsOlive() != g.olive {
				continue
			}
			v := series[s.Key]
			if v == nil || len(v.Dates) == 0 {
				sb.WriteString(fmt.Sprintf(
					"<tr class='empty'><td><b>%s</b></td><td>%s</td><td colspan='5'>暂无数据</td></tr>\n",
					s.Name, s.Market))
				continue
			}
			i := len(v.Dates) - 1
			// 主价格统一 USD/吨：只要当期有折算值就用。
			// 涨跌另算——只有上一期也有美元值时才比，否则宁可显示"—"也不混口径。
			hasCurUSD := i < len(v.USD) && v.USD[i] != nil
			canChg := hasCurUSD && i > 0 && v.USD[i-1] != nil
			cur := v.Native[i]
			var prev *float64
			switch {
			case canChg:
				cur, prev = v.USD[i], v.USD[i-1]
			case hasCurUSD:
				cur = v.USD[i] // 单点序列（如手工录入、刚接入的新源）也要显示美元
			case i > 0:
				prev = v.Native[i-1]
			}
			if cur == nil {
				sb.WriteString(fmt.Sprintf(
					"<tr><td><b>%s</b></td><td class='muted'>%s</td>"+
						"<td class='num future'>待人工核对</td><td class='num'>—</td>"+
						"<td class='num'>—</td><td class='num'>—</td>"+
						"<td class='muted nowrap'>%s</td></tr>\n", s.Name, s.Market, v.Dates[i]))
				continue
			}
			mainUnit := "USD/吨"
			mainDec := 0
			if !hasCurUSD {
				mainUnit, mainDec = s.Unit, 2
			}
			var chg, pct *float64
			cls, sign := "", ""
			if prev != nil {
				c := *cur - *prev
				chg = &c
				if *prev != 0 {
					p := c / *prev * 100
					pct = &p
				}
				if c > 0 {
					cls, sign = "up", "+"
				} else if c < 0 {
					cls = "down"
				}
			}
			chgTxt := "—"
			if chg != nil {
				chgTxt = fmt.Sprintf("<span class='%s'>%s%s</span>", cls, sign, fmtNum(chg, 2))
			}
			pctTxt := "—"
			if pct != nil {
				pctTxt = fmt.Sprintf("<span class='%s'>%s%.2f%%</span>", cls, sign, *pct)
			}
			dt, err := time.Parse("2006-01-02", v.Dates[i])
			gap := 999
			if err == nil {
				gap = int(today.Sub(dt).Hours() / 24)
			}
			// 日期与"滞后多少天"分两行：挤在一行会把最后一列顶出纸面（纵向打印时尤其明显）
			var fresh string
			switch {
			case gap >= 30:
				fresh = fmt.Sprintf("<span class='stale'>%s</span><span class='lag'>滞后 %d 天</span>", v.Dates[i], gap)
			case gap >= 9:
				fresh = fmt.Sprintf("<span class='mild'>%s</span><span class='lag'>%d 天前</span>", v.Dates[i], gap)
			default:
				fresh = fmt.Sprintf("<span class='fresh'>%s</span>", v.Dates[i])
			}
			tag := ""
			if s.Tag != "" {
				tag = "<span class='pill gray'>" + s.Tag + "</span>"
			}
			switch s.Role {
			case "policy_floor":
				tag = "<span class='pill'>政策价</span>"
			case "crosscheck":
				if s.Kind == "pinksheet" {
					tag = "<span class='pill gray'>月度</span>"
				} else {
					tag = "<span class='pill gray'>交叉验证</span>"
				}
			case "spread":
				tag = "<span class='pill blue'>价差</span>"
			}
			sb.WriteString(fmt.Sprintf(
				"<tr><td><b>%s</b> %s</td><td class='muted'>%s</td>"+
					"<td class='num'><b>%s</b><span class='unit'>%s</span></td>"+
					"<td class='num muted'>%s<span class='unit'>%s</span></td>"+
					"<td class='num'>%s</td><td class='num'>%s</td>"+
					"<td class='muted nowrap'>%s</td></tr>\n",
				s.Name, tag, s.Market,
				fmtNum(cur, mainDec), mainUnit,
				fmtNum(v.Native[i], 2), unitDisp(s.Unit),
				chgTxt, pctTxt, fresh))
		}
	}
	return sb.String()
}

type shotItem struct {
	Key string `json:"key"`
	Rel string `json:"rel"`
	Ext string `json:"ext"`
}

type shotDay struct {
	Date  string     `json:"date"`
	Items []shotItem `json:"items"`
}

func buildShots() []shotDay {
	ents, err := os.ReadDir(snapDir)
	if err != nil {
		return nil
	}
	var days []string
	for _, e := range ents {
		if e.IsDir() {
			days = append(days, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(days)))
	var out []shotDay
	for _, d := range days {
		var items []shotItem
		for _, f := range listSnapshot(d) {
			ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(f), "."))
			items = append(items, shotItem{
				Key: strings.TrimSuffix(f, filepath.Ext(f)),
				Rel: "snapshots/" + d + "/" + f,
				Ext: ext,
			})
		}
		if len(items) > 0 {
			out = append(out, shotDay{d, items})
		}
	}
	return out
}

func buildDashboard(cfg *Config) error {
	ensureAssets()
	rows := loadRows()
	series := buildSeries(rows, cfg)

	live := map[string]*Series{}
	for k, v := range series {
		has := false
		for _, x := range v.USD {
			if x != nil {
				has = true
				break
			}
		}
		if !has {
			for _, x := range v.Native {
				if x != nil {
					has = true
					break
				}
			}
		}
		if has {
			live[k] = v
		}
	}
	var soft, durum, olive, oliveSpread []string
	for _, s := range cfg.Sources {
		v, ok := live[s.Key]
		if !ok {
			continue
		}
		if s.IsOlive() {
			switch {
			case s.Kind == "derived":
				oliveSpread = append(oliveSpread, s.Key)
			case s.Role == "benchmark":
				olive = append(olive, s.Key) // 主图只放基准产地，交叉验证项留在表里
			}
			continue
		}
		if v.Grade == "soft" {
			soft = append(soft, s.Key)
		} else if v.Grade == "durum" {
			durum = append(durum, s.Key)
		}
	}

	// KPI 四张卡跨两个品种：前两张看小麦，后两张看橄榄油
	kpiKeys := []string{}
	for _, k := range []string{"cbot_srw", "fr_rouen_soft", "olive_es_jaen_evo", "olive_it_es_gap"} {
		if _, ok := live[k]; ok {
			kpiKeys = append(kpiKeys, k)
		}
	}

	d0, d1 := "", ""
	if len(rows) > 0 {
		ds := make([]string, 0, len(rows))
		for _, r := range rows {
			ds = append(ds, r.Date)
		}
		sort.Strings(ds)
		d0, d1 = ds[0], ds[len(ds)-1]
	}

	shotLabels := map[string]string{}
	meta := map[string]interface{}{}
	for _, s := range cfg.Sources {
		if s.ShotSlug != "" {
			shotLabels[s.ShotSlug] = s.label()
		}
		meta[s.Key] = map[string]string{"name": s.Name, "short": s.Short, "unit": s.Unit,
			"currency": s.Currency, "role": s.Role, "comm": s.Commodity}
	}

	payload := map[string]interface{}{
		"series":     live,
		"soft":       soft,
		"durum":      durum,
		"olive":      olive,
		"oliveGap":   oliveSpread,
		"kpiKeys":    kpiKeys,
		"d0":         d0,
		"d1":         d1,
		"built":      nowCST().Format("2006-01-02 15:04"),
		"cur":        map[string]string{"USD": "$", "EUR": "€", "TRY": "₺"},
		"shotLabels": shotLabels,
		"meta":       meta,
	}
	pj, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	shots := buildShots()
	sj, err := json.Marshal(shots)
	if err != nil {
		return err
	}
	nShots := 0
	for _, s := range shots {
		nShots += len(s.Items)
	}

	html := templateHTML
	repl := map[string]string{
		"__PAYLOAD__": string(pj),
		"__SHOTS__":   string(sj),
		"__TABLE__":   buildTable(series, cfg),
		"__D0__":      orDash(d0),
		"__D1__":      orDash(d1),
		"__BUILT__":   payload["built"].(string),
		"__TOTAL__":   strconv.Itoa(len(rows)),
		"__NSHOTS__":  strconv.Itoa(nShots),
	}
	for k, v := range repl {
		html = strings.ReplaceAll(html, k, v)
	}
	out := filepath.Join(root, "dashboard.html")
	if err := os.WriteFile(out, []byte(html), 0644); err != nil {
		return err
	}
	logf("生成 dashboard.html：%d 个序列 / %d 条记录 / %d 份存档", len(live), len(rows), nShots)
	return nil
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}
