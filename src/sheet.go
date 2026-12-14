package main

import (
	"archive/zip"
	"encoding/csv"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Point 一个报价点
type Point struct {
	Date  string
	Price float64
}

// ---------------------------------------------------------------------------
// XLSX 读取（只用标准库：xlsx 就是个 zip + 若干 xml）
// ---------------------------------------------------------------------------

type xlsxCell struct {
	R  string `xml:"r,attr"`
	T  string `xml:"t,attr"`
	V  string `xml:"v"`
	IS struct {
		T string `xml:"t"`
	} `xml:"is"`
}

type xlsxRow struct {
	R     string     `xml:"r,attr"`
	Cells []xlsxCell `xml:"c"`
}

type xlsxSheetXML struct {
	Rows []xlsxRow `xml:"sheetData>row"`
}

type xlsxWorkbook struct {
	Sheets []struct {
		Name string `xml:"name,attr"`
		RID  string `xml:"id,attr"`
	} `xml:"sheets>sheet"`
}

type xlsxRels struct {
	Rels []struct {
		ID     string `xml:"Id,attr"`
		Target string `xml:"Target,attr"`
	} `xml:"Relationship"`
}

// colIndex 把 "B12" 这类引用转成 0 基列号
func colIndex(ref string) int {
	n := 0
	for _, ch := range ref {
		if ch >= 'A' && ch <= 'Z' {
			n = n*26 + int(ch-'A'+1)
		} else if ch >= 'a' && ch <= 'z' {
			n = n*26 + int(ch-'a'+1)
		} else {
			break
		}
	}
	return n - 1
}

func excelDate(serial float64) string {
	if serial < 1 || serial > 90000 {
		return ""
	}
	base := time.Date(1899, 12, 30, 0, 0, 0, 0, time.UTC)
	return base.AddDate(0, 0, int(serial)).Format("2006-01-02")
}

// readXlsxSheet 返回指定 sheet 的二维字符串表
func readXlsxSheet(file, sheetName string) ([][]string, error) {
	zr, err := zip.OpenReader(file)
	if err != nil {
		return nil, err
	}
	defer zr.Close()

	read := func(name string) ([]byte, error) {
		for _, f := range zr.File {
			if f.Name == name {
				rc, err := f.Open()
				if err != nil {
					return nil, err
				}
				defer rc.Close()
				return io.ReadAll(rc)
			}
		}
		return nil, fmt.Errorf("xlsx 内缺少 %s", name)
	}

	// 共享字符串
	var shared []string
	if b, err := read("xl/sharedStrings.xml"); err == nil {
		var sst struct {
			SI []struct {
				T string `xml:"t"`
				R []struct {
					T string `xml:"t"`
				} `xml:"r"`
			} `xml:"si"`
		}
		if xml.Unmarshal(b, &sst) == nil {
			for _, si := range sst.SI {
				if si.T != "" {
					shared = append(shared, si.T)
					continue
				}
				var sb strings.Builder
				for _, r := range si.R {
					sb.WriteString(r.T)
				}
				shared = append(shared, sb.String())
			}
		}
	}

	// 工作簿 -> sheet 路径
	wbBytes, err := read("xl/workbook.xml")
	if err != nil {
		return nil, err
	}
	var wb xlsxWorkbook
	if err := xml.Unmarshal(wbBytes, &wb); err != nil {
		return nil, err
	}
	target := ""
	for _, s := range wb.Sheets {
		if s.Name == sheetName {
			target = s.RID
			break
		}
	}
	if target == "" {
		return nil, fmt.Errorf("找不到工作表 %s", sheetName)
	}
	relsBytes, err := read("xl/_rels/workbook.xml.rels")
	if err != nil {
		return nil, err
	}
	var rels xlsxRels
	xml.Unmarshal(relsBytes, &rels)
	sheetPath := ""
	for _, r := range rels.Rels {
		if r.ID == target {
			sheetPath = "xl/" + strings.TrimPrefix(path.Clean(r.Target), "/")
			if strings.HasPrefix(r.Target, "/") {
				sheetPath = strings.TrimPrefix(r.Target, "/")
			}
			break
		}
	}
	if sheetPath == "" {
		return nil, fmt.Errorf("找不到工作表文件")
	}

	sheetBytes, err := read(sheetPath)
	if err != nil {
		return nil, err
	}
	var sx xlsxSheetXML
	if err := xml.Unmarshal(sheetBytes, &sx); err != nil {
		return nil, err
	}

	rows := make([][]string, 0, len(sx.Rows))
	for _, r := range sx.Rows {
		vals := map[int]string{}
		maxc := -1
		for _, c := range r.Cells {
			ci := colIndex(c.R)
			if ci < 0 {
				continue
			}
			val := c.V
			switch c.T {
			case "s":
				if idx, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && idx >= 0 && idx < len(shared) {
					val = shared[idx]
				}
			case "str":
				// 公式字符串结果，原样
			case "inlineStr":
				val = c.IS.T
			}
			vals[ci] = strings.TrimSpace(val)
			if ci > maxc {
				maxc = ci
			}
		}
		line := make([]string, maxc+1)
		for k, v := range vals {
			line[k] = v
		}
		rows = append(rows, line)
	}
	return rows, nil
}

// ---------------------------------------------------------------------------
// 欧盟农产品数据门户 API（谷物现货周报）
//
// 官方 JSON 接口：https://api.tech.ec.europa.eu/agrifood/api/cereal/prices
// 返回全体成员国的逐周现货价（约 20 万条、1.5MB），比原来的 39MB zip 快得多，
// 也更稳定。文档见 https://api.tech.ec.europa.eu/agrifood/v3/api-docs
// ---------------------------------------------------------------------------

type agriPriceRec struct {
	MemberStateCode string `json:"memberStateCode"`
	MarketName      string `json:"marketName"`
	ProductName     string `json:"productName"`
	StageName       string `json:"stageName"`
	Price           string `json:"price"`
	BeginDate       string `json:"beginDate"`
	EndDate         string `json:"endDate"`
}

// parseEUPrice 解析 "€1.234,56" / "€240,92" 这类欧洲写法的金额
func parseEUPrice(s string) (float64, bool) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, false
	}
	s = strings.NewReplacer("€", "", "$", "", "\u00a0", "", " ", "").Replace(s)
	if strings.Contains(s, ",") { // 逗号是小数点，点是千分位
		s = strings.ReplaceAll(s, ".", "")
		s = strings.ReplaceAll(s, ",", ".")
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v <= 0 {
		return 0, false
	}
	return v, true
}

// parseDMY "23/11/2026" -> "2026-11-23"
func parseDMY(s string) string {
	t, err := time.Parse("02/01/2006", strings.TrimSpace(s))
	if err != nil {
		return ""
	}
	return t.Format("2006-01-02")
}

// agriCerealPrices 拉欧盟谷物价格 API -> {"国家|市场|产品|环节": 序列}
//
// 全量返回有 70MB（20 万条），但配置里只用到少数几个国家。
// 按 memberStateCodes 过滤后能降到几 MB，下载快一个数量级。
func agriCerealPrices(cfg *Config, force bool) (map[string][]Point, error) {
	states := []string{}
	seenState := map[string]bool{}
	for _, src := range cfg.Sources {
		if src.Kind == "agri_api" && src.MemberState != "" && !seenState[src.MemberState] {
			seenState[src.MemberState] = true
			states = append(states, src.MemberState)
		}
	}
	tag := strings.Join(states, "-")
	if tag == "" {
		tag = "all"
	}
	p := filepath.Join(cacheDir, "agri_cereal_"+tag+".json")
	if force || !cacheFresh(p, cfg.Cache.RefreshDays) {
		logf("更新欧盟谷物价格 API（国家：%s）…", tag)
		u := cfg.Cache.AgriAPI
		if u == "" {
			u = "https://api.tech.ec.europa.eu/agrifood/api/cereal/prices"
		}
		if len(states) > 0 {
			q := make([]string, 0, len(states))
			for _, st := range states {
				q = append(q, "memberStateCodes="+url.QueryEscape(st))
			}
			sep := "?"
			if strings.Contains(u, "?") {
				sep = "&"
			}
			u += sep + strings.Join(q, "&")
		}
		b, err := httpBytes(u, 10*time.Minute)
		if err != nil || len(b) < 200000 || !json.Valid(b) {
			if _, statErr := os.Stat(p); statErr == nil {
				logf("  API 下载失败，改用本地缓存继续")
			} else {
				if err == nil {
					err = fmt.Errorf("返回内容不完整（%d 字节）", len(b))
				}
				return nil, fmt.Errorf("谷物价格 API 下载失败: %v", err)
			}
		} else if err := os.WriteFile(p, b, 0644); err != nil {
			logf("  缓存写入失败: %v", err)
		}
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return nil, err
	}
	var recs []agriPriceRec
	if err := json.Unmarshal(b, &recs); err != nil {
		return nil, fmt.Errorf("谷物价格 API 内容解析失败: %v", err)
	}
	type cell struct {
		date  string
		price float64
	}
	seen := map[string]map[string]float64{}
	for _, r := range recs {
		v, ok := parseEUPrice(r.Price)
		if !ok {
			continue
		}
		d := parseDMY(r.BeginDate)
		if d == "" {
			continue
		}
		k := r.MemberStateCode + "|" + r.MarketName + "|" + r.ProductName + "|" + r.StageName
		if seen[k] == nil {
			seen[k] = map[string]float64{}
		}
		seen[k][d] = v
	}
	out := map[string][]Point{}
	for k, days := range seen {
		ser := make([]Point, 0, len(days))
		for d, v := range days {
			ser = append(ser, Point{d, v})
		}
		sort.Slice(ser, func(a, b int) bool { return ser[a].Date < ser[b].Date })
		out[k] = ser
	}
	logf("  谷物 API：%d 个市场组合，最新报价周 %s", len(out), latestDate(out))
	return out, nil
}

func latestDate(m map[string][]Point) string {
	best := ""
	for _, ser := range m {
		if n := len(ser); n > 0 && ser[n-1].Date > best {
			best = ser[n-1].Date
		}
	}
	return best
}

// pickAgriSeries 先按「国家|市场|产品|环节」精确匹配；环节对不上时，
// 退回同国家+市场+产品下数据最长的那个环节（防止官方改了环节措辞就断供）。
func pickAgriSeries(m map[string][]Point, s Source) []Point {
	k := s.MemberState + "|" + s.MarketName + "|" + s.ProductName + "|" + s.StageName
	if ser, ok := m[k]; ok && len(ser) > 0 {
		return ser
	}
	pre := s.MemberState + "|" + s.MarketName + "|" + s.ProductName + "|"
	var best []Point
	for key, ser := range m {
		if strings.HasPrefix(key, pre) && len(ser) > len(best) {
			best = ser
		}
	}
	return best
}

// ---------------------------------------------------------------------------
// 世界银行商品价格月报（Pink Sheet）
//
// 欧盟委员会的世界谷物价格周报（circabc .../cereals-world-prices.xlsx）已下线，
// 官方未提供替代接口。美湾软红冬麦 FOB 改用世行 Pink Sheet 的 "Wheat, US SRW"
// ——同为墨西哥湾 FOB、美元/吨，只是频率为月度。
// ---------------------------------------------------------------------------

func pinkSheetPrices(cfg *Config, force bool) (map[string][]Point, error) {
	p := filepath.Join(cacheDir, "wb_pinksheet.xlsx")
	if force || !cacheFresh(p, cfg.Cache.RefreshDays) {
		logf("更新世界银行商品价格月报（Pink Sheet）…")
		tmp := p + ".tmp"
		if err := download(cfg.Cache.PinkSheet, tmp, 300000); err != nil {
			if _, statErr := os.Stat(p); statErr != nil {
				return nil, fmt.Errorf("世行价格表下载失败: %v", err)
			}
			logf("  下载失败，改用本地缓存继续")
		} else if err := os.Rename(tmp, p); err != nil {
			logf("  缓存替换失败: %v", err)
		}
	}
	rows, err := readXlsxSheet(p, "Monthly Prices")
	if err != nil {
		return nil, err
	}
	hi := -1
	for i, r := range rows {
		for _, c := range r {
			if c == "Wheat, US SRW" {
				hi = i
				break
			}
		}
		if hi >= 0 {
			break
		}
	}
	if hi < 0 {
		return nil, fmt.Errorf("世行价格表里找不到「Wheat, US SRW」列")
	}
	cols := map[string]int{}
	for j, c := range rows[hi] {
		if c != "" {
			cols[c] = j
		}
	}
	out := map[string][]Point{}
	for _, r := range rows[hi+1:] {
		if len(r) == 0 {
			continue
		}
		m := strings.TrimSpace(r[0]) // "2026M11"
		if len(m) != 7 || m[4] != 'M' {
			continue
		}
		y, err1 := strconv.Atoi(m[:4])
		mo, err2 := strconv.Atoi(m[5:])
		if err1 != nil || err2 != nil || mo < 1 || mo > 12 {
			continue
		}
		// 记在该月最后一天，避免月度点插进周度序列中间造成锯齿
		last := time.Date(y, time.Month(mo)+1, 0, 0, 0, 0, 0, time.UTC)
		if last.Year() < 2016 { // 图表最长看 5 年，更早的月度点只会把横轴拉长
			continue
		}
		d := last.Format("2006-01-02")
		for name, j := range cols {
			if j >= len(r) || strings.TrimSpace(r[j]) == "" {
				continue
			}
			if v, err := strconv.ParseFloat(strings.TrimSpace(r[j]), 64); err == nil && v > 0 {
				out[name] = append(out[name], Point{d, v})
			}
		}
	}
	for k := range out {
		sort.Slice(out[k], func(a, b int) bool { return out[k][a].Date < out[k][b].Date })
	}
	logf("  世行月报：%d 个序列，最新月 %s", len(out), latestDate(out))
	return out, nil
}

// worldPrices 读欧盟世界谷物价格表 -> {列名: 序列}
// 注意：该表左半区是美元/吨、右半区是欧元/吨，列名重复，只取美元区（列 1..11）
func worldPrices(cfg *Config, force bool) (map[string][]Point, error) {
	p := filepath.Join(cacheDir, "world_prices.xlsx")
	if force || !cacheFresh(p, cfg.Cache.RefreshDays) {
		logf("更新欧盟世界谷物价格表…")
		tmp := p + ".tmp"
		if err := download(cfg.Cache.WorldXlsx, tmp, 50000); err != nil {
			if _, statErr := os.Stat(p); statErr != nil {
				return nil, fmt.Errorf("世界谷物价格表下载失败: %v", err)
			}
			logf("  下载失败，改用本地已有缓存继续")
		} else {
			os.Rename(tmp, p)
		}
	}
	rows, err := readXlsxSheet(p, "Data")
	if err != nil {
		return nil, err
	}
	if len(rows) < 3 {
		return nil, fmt.Errorf("世界谷物价格表内容异常")
	}
	header := rows[1]
	out := map[string][]Point{}
	const usdLast = 11
	for i := 1; i <= usdLast && i < len(header); i++ {
		if header[i] != "" {
			out[header[i]] = nil
		}
	}
	for _, row := range rows[2:] {
		if len(row) == 0 || row[0] == "" {
			continue
		}
		serial, err := strconv.ParseFloat(row[0], 64)
		if err != nil {
			continue
		}
		d := excelDate(serial)
		if d == "" {
			continue
		}
		for i := 1; i <= usdLast && i < len(row) && i < len(header); i++ {
			if header[i] == "" || row[i] == "" {
				continue
			}
			v, err := strconv.ParseFloat(row[i], 64)
			if err != nil {
				continue
			}
			out[header[i]] = append(out[header[i]], Point{d, v})
		}
	}
	for k := range out {
		sort.Slice(out[k], func(a, b int) bool { return out[k][a].Date < out[k][b].Date })
	}
	return out, nil
}

// euMemberPrices 读欧盟成员国现货周报（zip 内一个大 CSV）-> {"IT|Soft wheat|Bologna": 序列}
func euMemberPrices(cfg *Config, force bool) (map[string][]Point, error) {
	zp := filepath.Join(cacheDir, "eu_ms_raw.zip")
	if force || !cacheFresh(zp, cfg.Cache.RefreshDays) {
		logf("更新欧盟成员国现货周报（约 2MB，官网限速，可能要 1-3 分钟）…")
		// 先下到临时文件并校验完整性，通过才替换旧包。
		// 之前直接覆盖，曾出现只下了 2.2MB 中的一截、zip 打不开，把好包也一起弄坏的情况。
		tmp := zp + ".tmp"
		var lastErr error
		for attempt := 1; attempt <= 2; attempt++ {
			os.Remove(tmp)
			if err := download(cfg.Cache.EuMsZip, tmp, 1000000); err != nil {
				lastErr = err
			}
			if zipOK(tmp) {
				if err := os.Rename(tmp, zp); err == nil {
					lastErr = nil
					break
				}
			}
			if lastErr == nil {
				lastErr = fmt.Errorf("下载的数据包不完整")
			}
			logf("  第 %d 次下载不完整，重试…", attempt)
		}
		if lastErr != nil {
			os.Remove(tmp)
			if !zipOK(zp) {
				return nil, fmt.Errorf("欧盟成员国数据包下载失败: %v", lastErr)
			}
			logf("  沿用上次完好的数据包继续")
		}
	}
	zr, err := zip.OpenReader(zp)
	if err != nil {
		return nil, fmt.Errorf("数据包损坏: %v", err)
	}
	defer zr.Close()
	var target *zip.File
	for _, f := range zr.File {
		if strings.HasSuffix(strings.ToLower(f.Name), ".csv") {
			target = f
			break
		}
	}
	if target == nil {
		return nil, fmt.Errorf("数据包内没有 CSV")
	}
	rc, err := target.Open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()

	r := csv.NewReader(rc)
	r.LazyQuotes = true
	r.FieldsPerRecord = -1
	r.ReuseRecord = false
	head, err := r.Read()
	if err != nil {
		return nil, err
	}
	idx := map[string]int{}
	for i, h := range head {
		idx[strings.TrimSpace(strings.TrimPrefix(h, "\ufeff"))] = i
	}
	need := []string{"Member State Code", "Product Group Name", "Market Name",
		"Product Stage Name", "Week - Begin Date", "EU Price"}
	for _, n := range need {
		if _, ok := idx[n]; !ok {
			return nil, fmt.Errorf("CSV 缺少字段 %s", n)
		}
	}
	out := map[string][]Point{}
	for {
		rec, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			continue
		}
		get := func(n string) string {
			i := idx[n]
			if i < len(rec) {
				return strings.TrimSpace(rec[i])
			}
			return ""
		}
		grp := get("Product Group Name")
		if grp != "Soft wheat" && grp != "Durum wheat" {
			continue
		}
		if !strings.Contains(get("Product Stage Name"), "Deliver to first customer") {
			continue
		}
		raw := strings.ReplaceAll(strings.ReplaceAll(get("EU Price"), "€", ""), ",", ".")
		raw = strings.ReplaceAll(raw, " ", "")
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			continue
		}
		d := get("Week - Begin Date")
		if len(d) > 10 {
			d = d[:10]
		}
		if len(d) != 10 {
			continue
		}
		k := get("Member State Code") + "|" + grp + "|" + get("Market Name")
		out[k] = append(out[k], Point{d, v})
	}
	for k := range out {
		sort.Slice(out[k], func(a, b int) bool { return out[k][a].Date < out[k][b].Date })
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// 橄榄油（欧盟委员会周度价格表）
// Data 页是长表：MemberState | 代码 | Product | Category | ReferenceFrom |
// ReferenceTo | Price | Market | Prod …
// Price 原单位 EUR/100kg，这里统一折成 EUR/kg（行业习惯报 3.11 而不是 311）
// ---------------------------------------------------------------------------

func olivePrices(cfg *Config, force bool) (map[string][]Point, error) {
	p := filepath.Join(cacheDir, "olive_prices.xlsx")
	if force || !cacheFresh(p, cfg.Cache.RefreshDays) {
		logf("更新欧盟橄榄油周度价格表（约 3MB，官网限速，可能要 1-3 分钟）…")
		tmp := p + ".tmp"
		var lastErr error
		for attempt := 1; attempt <= 2; attempt++ {
			os.Remove(tmp)
			if err := download(cfg.Cache.OliveXlsx, tmp, 500000); err != nil {
				lastErr = err
			} else if zipOK(tmp) {
				// xlsx 本质是 zip，复用同一个完整性校验，防半截文件覆盖好数据
				if err := os.Rename(tmp, p); err == nil {
					lastErr = nil
					break
				}
			} else {
				lastErr = fmt.Errorf("下载的数据文件不完整")
			}
			if lastErr != nil {
				logf("  第 %d 次下载不完整，重试…", attempt)
			}
		}
		if lastErr != nil {
			os.Remove(tmp)
			if !zipOK(p) {
				return nil, fmt.Errorf("橄榄油价格表下载失败: %v", lastErr)
			}
			logf("  沿用上次完好的价格表继续")
		}
	}

	rows, err := readXlsxSheet(p, "Data")
	if err != nil {
		return nil, err
	}
	if len(rows) < 10 {
		return nil, fmt.Errorf("橄榄油价格表内容异常（仅 %d 行）", len(rows))
	}
	idx := map[string]int{}
	for i, h := range rows[0] {
		idx[strings.TrimSpace(h)] = i
	}
	ci, ok1 := idx["Member State"]
	pi, ok2 := idx["Price"]
	mi, ok3 := idx["Market"]
	di, ok4 := idx["ReferenceFrom"]
	fi, ok5 := idx["Prod"]
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return nil, fmt.Errorf("价格表字段不符（缺 Member State/Price/Market/ReferenceFrom/Prod）")
	}
	cell := func(r []string, i int) string {
		if i < len(r) {
			return strings.TrimSpace(r[i])
		}
		return ""
	}

	out := map[string][]Point{}
	for _, r := range rows[1:] {
		if len(r) == 0 {
			continue
		}
		raw := strings.ReplaceAll(cell(r, pi), ",", ".")
		if raw == "" {
			continue
		}
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil || v <= 0 {
			continue
		}
		d := cell(r, di)
		if len(d) > 10 {
			d = d[:10]
		}
		if len(d) != 10 || d[4] != '-' {
			if serial, e2 := strconv.ParseFloat(d, 64); e2 == nil {
				d = excelDate(serial)
			}
		}
		if len(d) != 10 {
			continue
		}
		k := cell(r, ci) + "|" + cell(r, mi) + "|" + cell(r, fi)
		out[k] = append(out[k], Point{d, v / 100.0})
	}
	for k := range out {
		sort.Slice(out[k], func(a, b int) bool { return out[k][a].Date < out[k][b].Date })
	}
	return out, nil
}
