package main

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// getFX 返回 "1 单位外币 = 多少美元"
func getFX(cfg *Config) map[string]float64 {
	fallback := map[string]float64{"USD": 1.0, "EUR": 1.08, "TRY": 0.024, "CNY": 0.14}
	u := cfg.FX.URL
	if u == "" {
		u = "https://open.er-api.com/v6/latest/USD"
	}
	b, err := httpBytes(u, 25*time.Second)
	if err != nil {
		logf("汇率获取失败，用兜底值: %v", err)
		return fallback
	}
	var js struct {
		Rates map[string]float64 `json:"rates"`
	}
	if err := json.Unmarshal(b, &js); err != nil {
		logf("汇率解析失败，用兜底值")
		return fallback
	}
	fx := map[string]float64{"USD": 1.0}
	for _, cur := range []string{"EUR", "TRY", "CNY"} {
		if v, ok := js.Rates[cur]; ok && v > 0 {
			fx[cur] = 1.0 / v
		}
	}
	logf("汇率 OK: EUR/USD=%.4f  USD/TRY=%.3f", fx["EUR"], 1/fx["TRY"])
	return fx
}

// cnbcQuote 取 CNBC 实时/收盘报价（美分/蒲式耳）
func cnbcQuote(symbol string) (float64, string, error) {
	u := "https://quote.cnbc.com/quote-html-webservice/restQuote/symbolType/symbol" +
		"?symbols=" + url.QueryEscape(symbol) +
		"&requestMethod=itv&noform=1&partnerId=2&fund=1&output=json"
	b, err := httpBytes(u, 30*time.Second)
	if err != nil {
		return 0, "", err
	}
	var js struct {
		R struct {
			Q []struct {
				Symbol    string `json:"symbol"`
				Last      string `json:"last"`
				Code      int    `json:"code"`
				Name      string `json:"name"`
				ChangePct string `json:"change_pct"`
				Time      string `json:"last_timedate"`
			} `json:"FormattedQuote"`
		} `json:"FormattedQuoteResult"`
	}
	if err := json.Unmarshal(b, &js); err != nil {
		return 0, "", err
	}
	if len(js.R.Q) == 0 {
		return 0, "", fmt.Errorf("CNBC 无返回")
	}
	q := js.R.Q[0]
	if q.Code != 0 || q.Last == "" {
		return 0, "", fmt.Errorf("CNBC 无数据: %s", q.Symbol)
	}
	v, err := strconv.ParseFloat(strings.ReplaceAll(q.Last, ",", ""), 64)
	if err != nil {
		return 0, "", err
	}
	note := fmt.Sprintf("%s · 当日 %s · %s", q.Name, q.ChangePct, q.Time)
	return v, strings.TrimSpace(note), nil
}

// cnbcHistory 取历史日线，period: 1Y / 5Y / 10Y
func cnbcHistory(symbol, period string) ([]Point, error) {
	if period == "" {
		period = "1Y"
	}
	u := "https://ts-api.cnbc.com/harmony/app/charts/" + period + ".json?symbol=" + url.QueryEscape(symbol)
	b, err := httpBytes(u, 45*time.Second)
	if err != nil {
		return nil, err
	}
	var js struct {
		BarData struct {
			Bars []struct {
				TradeTime string `json:"tradeTime"`
				Close     string `json:"close"`
			} `json:"priceBars"`
		} `json:"barData"`
	}
	if err := json.Unmarshal(b, &js); err != nil {
		return nil, err
	}
	var out []Point
	for _, bar := range js.BarData.Bars {
		t := bar.TradeTime
		if len(t) < 8 {
			continue
		}
		d := fmt.Sprintf("%s-%s-%s", t[0:4], t[4:6], t[6:8])
		v, err := strconv.ParseFloat(bar.Close, 64)
		if err != nil {
			continue
		}
		out = append(out, Point{d, v})
	}
	return out, nil
}

// cleanHTMLNote 把匹配片段做成能直接显示的说明文字：
// 去掉 <strong> 这类标签和实体，避免看板上出现 "avg <strong>€3.15"。
var htmlTagRe = regexp.MustCompile(`<[^>]*>`)

func cleanHTMLNote(s string) string {
	s = htmlTagRe.ReplaceAllString(s, " ")
	s = strings.ReplaceAll(s, "&amp;", "&")
	s = strings.ReplaceAll(s, "&nbsp;", " ")
	return strings.Join(strings.Fields(s), " ")
}

// scrapePrice 从普通网页里按「锚点 + 正则」抠出一个价格。
// 用于没有公开接口、只能读页面的来源（如突尼斯出口价）。
func scrapePrice(src Source) (float64, string, error) {
	body, err := httpBytes(src.URL, 45*time.Second)
	if err != nil {
		return 0, "", err
	}
	html := string(body)
	seg := html
	if src.Anchor != "" {
		i := strings.Index(html, src.Anchor)
		if i < 0 {
			i = strings.Index(strings.ToLower(html), strings.ToLower(src.Anchor))
		}
		if i < 0 {
			return 0, "", fmt.Errorf("页面未找到锚点「%s」，可能改版", src.Anchor)
		}
		seg = html[i:]
		if len(seg) > 1200 {
			seg = seg[:1200]
		}
	}
	pat := src.Pattern
	if pat == "" {
		pat = `€\s*([0-9]+(?:[.,][0-9]+)?)`
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return 0, "", fmt.Errorf("正则无效: %v", err)
	}
	m := re.FindStringSubmatch(seg)
	if len(m) < 2 {
		return 0, "", fmt.Errorf("锚点后就近范围没匹配到价格")
	}
	v, err := strconv.ParseFloat(strings.Replace(m[1], ",", ".", 1), 64)
	if err != nil || v <= 0 || v > 1000 {
		return 0, "", fmt.Errorf("价格异常: %s", m[1])
	}
	return v, cleanHTMLNote(m[0]), nil
}

// scrapeIndexed 周报类页面专用：先抓列表页找出最新一期，再进详情页按锚点取出
// 「价格 + 成交日期」。适用于 URL 每周变化、但列表页固定的来源
// （如 zeytin.net 的土耳其交易所周报）。
// 返回已折算成 EUR/kg 的数值、成交日期（取不到则返回空）和一句日志说明。
func scrapeIndexed(src Source, fx map[string]float64) (float64, string, string, error) {
	list, err := httpBytes(src.IndexURL, 40*time.Second)
	if err != nil {
		return 0, "", "", fmt.Errorf("列表页抓取失败: %v", err)
	}
	re, err := regexp.Compile(src.IndexPat)
	if err != nil {
		return 0, "", "", fmt.Errorf("列表页正则无效: %v", err)
	}
	best, bestY, bestW := "", 0, 0
	for _, m := range re.FindAllStringSubmatch(string(list), -1) {
		if len(m) < 2 {
			continue
		}
		var y, w int
		if _, err := fmt.Sscanf(m[1], "%d-h%d", &y, &w); err != nil {
			continue
		}
		if y > bestY || (y == bestY && w > bestW) {
			best, bestY, bestW = m[1], y, w
		}
	}
	if best == "" {
		return 0, "", "", fmt.Errorf("列表页没找到期号")
	}

	body, err := httpBytes(strings.Replace(src.URLTmpl, "{issue}", best, 1), 45*time.Second)
	if err != nil {
		return 0, "", "", fmt.Errorf("%s 详情页抓取失败: %v", best, err)
	}
	html := string(body)
	i := strings.Index(html, src.Anchor)
	if i < 0 {
		return 0, "", "", fmt.Errorf("%s 页面未找到锚点「%s」", best, src.Anchor)
	}
	seg := html[i:]
	if len(seg) > 400 {
		seg = seg[:400]
	}

	pat := src.Pattern
	if pat == "" {
		pat = `<td>([0-9]+(?:[.,][0-9]+)?)</td>`
	}
	reP, err := regexp.Compile(pat)
	if err != nil {
		return 0, "", "", fmt.Errorf("价格正则无效: %v", err)
	}
	mp := reP.FindStringSubmatch(seg)
	if len(mp) < 2 {
		return 0, "", "", fmt.Errorf("%s 锚点后没匹配到价格", best)
	}
	raw := strings.Replace(mp[1], ",", ".", 1)
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v <= 0 || v > 100000 {
		return 0, "", "", fmt.Errorf("%s 价格异常: %s", best, mp[1])
	}

	// 成交日期：页面上是 dd.mm.yyyy，交易所只在真正有成交的日子登记，
	// 所以这个日期往往比抓取日早几天，必须按它落点，否则图上会显示成"当天数据"。
	day := ""
	reD := regexp.MustCompile(`<td>([0-9]{2})\.([0-9]{2})\.([0-9]{4})</td>`)
	if md := reD.FindStringSubmatch(seg); len(md) == 4 {
		day = fmt.Sprintf("%s-%s-%s", md[3], md[2], md[1])
	}

	orig, cur := v, src.FxFrom
	if cur != "" && cur != "EUR" && fx[cur] > 0 && fx["EUR"] > 0 {
		v = v * fx[cur] / fx["EUR"]
	}
	note := fmt.Sprintf("%s 期 · 原始 %.2f %s/kg", best, orig, cur)
	if cur != "" && cur != "EUR" {
		note += fmt.Sprintf(" → %.2f EUR/kg", v)
	}
	if day != "" {
		note += " · 成交日 " + day
	}
	return v, day, note, nil
}

// comextSeries 从 Eurostat Comext 取「某一产地 → 欧盟」的月度橄榄油进口数据，
// 用 进口额 ÷ 进口量 算出 CIF 到岸均价（€/kg）。
//
// 这是唯一一份能覆盖全世界所有产地的官方橄榄油价格：欧盟成员国也好、突尼斯摩洛哥也罢，
// 只要往欧盟卖油就有报关记录。代价是口径为 CIF 到岸价（含运费保险），
// 比产地出厂价高约 10%，且月度发布、滞后约 2 个月，只能做横向对照，不能当当期报价。
func comextSeries(src Source) ([]Point, error) {
	ds := src.DataSet
	if ds == "" {
		ds = "DS-045409"
	}
	product := src.Product
	if product == "" {
		product = "1509"
	}
	months := src.Months
	if months <= 0 {
		months = 24
	}
	u := "https://ec.europa.eu/eurostat/api/comext/dissemination/statistics/1.0/data/" + ds +
		"?format=JSON&lang=EN&freq=M&reporter=EU27_2020&partner=" + url.QueryEscape(src.Partner) +
		"&product=" + url.QueryEscape(product) + "&flow=1" +
		"&indicators=VALUE_IN_EUROS&indicators=QUANTITY_IN_100KG" +
		"&lastTimePeriod=" + strconv.Itoa(months)

	body, err := httpBytes(u, 60*time.Second)
	if err != nil {
		return nil, err
	}

	var r struct {
		ID    []string           `json:"id"`
		Size  []int              `json:"size"`
		Value map[string]float64 `json:"value"`
		Dim   map[string]struct {
			Category struct {
				Index map[string]int `json:"index"`
			} `json:"category"`
		} `json:"dimension"`
	}
	if err := json.Unmarshal(body, &r); err != nil {
		return nil, fmt.Errorf("Comext 返回不是预期 JSON: %v", err)
	}
	if len(r.ID) == 0 || len(r.Size) != len(r.ID) {
		return nil, fmt.Errorf("Comext 返回结构异常")
	}

	// 展平索引：dim0*size1*size2... + dim1*size2... + ...，和 Eurostat 的存储顺序一致
	flat := func(over map[string]int) int {
		f := 0
		for i, d := range r.ID {
			v, ok := over[d]
			if !ok {
				v = 0
			}
			f = f*r.Size[i] + v
		}
		return f
	}

	times := r.Dim["time"].Category.Index
	if len(times) == 0 {
		return nil, fmt.Errorf("Comext 没返回时间轴")
	}
	type kv struct {
		t string
		i int
	}
	list := make([]kv, 0, len(times))
	for t, i := range times {
		list = append(list, kv{t, i})
	}
	sort.Slice(list, func(a, b int) bool { return list[a].t < list[b].t })

	var out []Point
	for _, e := range list {
		eur := r.Value[strconv.Itoa(flat(map[string]int{
			"indicators": 0, "time": e.i,
		}))] // VALUE_IN_EUROS
		qty := r.Value[strconv.Itoa(flat(map[string]int{
			"indicators": 1, "time": e.i,
		}))] // QUANTITY_IN_100KG
		if eur <= 0 || qty <= 0 {
			continue
		}
		// 月份记为该月最后一天，避免同一月的多点
		tm, err := time.Parse("2006-01", e.t)
		if err != nil {
			continue
		}
		day := tm.AddDate(0, 1, -1).Format("2006-01-02")
		out = append(out, Point{Date: day, Price: eur / (qty * 100)})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("Comext 该产地在最近 %d 个月内无进口记录", months)
	}
	return out, nil
}
