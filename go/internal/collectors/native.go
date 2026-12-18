package collectors

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/EdgarLi-Xun/StockAI/go/internal/core"
	"github.com/EdgarLi-Xun/StockAI/go/internal/engine"
	"github.com/dslipak/pdf"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/transform"
)

// Endpoints holds configurable upstream URLs so unit tests can inject httptest servers.
type Endpoints struct {
	SSESoaURL      string
	CNInfoBase     string
	CNInfoStatic   string
	BLSCPIURL      string
	SinaHQBase     string
	SinaKLineURL   string
	EastMoneyKLine string
	EastMoneySpot  string
	EastMoneyStock string
	EastMoneyFund  string
	FundListJSURL  string
	FundEstimate   string
	SGEQuoteURL    string
}

func DefaultEndpoints() Endpoints {
	return Endpoints{
		SSESoaURL:      "https://query.sse.com.cn/commonSoaQuery.do",
		CNInfoBase:     "https://www.cninfo.com.cn",
		CNInfoStatic:   "https://static.cninfo.com.cn",
		BLSCPIURL:      BLSCPIURL,
		SinaHQBase:     "https://hq.sinajs.cn",
		SinaKLineURL:   "https://money.finance.sina.com.cn/quotes_service/api/json_v2.php/CN_MarketData.getKLineData",
		EastMoneyKLine: "https://push2his.eastmoney.com/api/qt/stock/kline/get",
		EastMoneySpot:  "https://push2.eastmoney.com/api/qt/ulist.np/get",
		EastMoneyStock: "https://push2.eastmoney.com/api/qt/stock/get",
		EastMoneyFund:  "https://api.fund.eastmoney.com/f10/lsjz",
		FundListJSURL:  "https://fund.eastmoney.com/js/fundcode_search.js",
		FundEstimate:   "https://fundgz.1234567.com.cn/js",
		SGEQuoteURL:    "https://www.sge.com.cn/graph/Dailyhq",
	}
}

// NativeClient implements pure-Go HTTP collectors with context timeout isolation.
type NativeClient struct {
	HTTP         *http.Client
	Endpoints    Endpoints
	ExtractPDF   func(pdfBytes []byte) (string, error)
	Now          func() time.Time
}

func NewNativeClient(httpClient *http.Client) *NativeClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: 20 * time.Second}
	}
	return &NativeClient{
		HTTP:       httpClient,
		Endpoints:  DefaultEndpoints(),
		ExtractPDF: ExtractPDFTextFirst2Pages,
		Now:        core.NowShanghai,
	}
}

// ExtractPDFTextFirst2Pages extracts plain text from the first two pages of an in-memory PDF.
func ExtractPDFTextFirst2Pages(data []byte) (string, error) {
	if !bytes.HasPrefix(data, []byte("%PDF-")) {
		return "", errors.New("附件并非 PDF")
	}
	r, err := pdf.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return "", err
	}
	pages := r.NumPage()
	if pages > 2 {
		pages = 2
	}
	var out strings.Builder
	for i := 1; i <= pages; i++ {
		p := r.Page(i)
		if p.V.IsNull() {
			continue
		}
		txt, err := p.GetPlainText(nil)
		if err != nil {
			continue
		}
		if out.Len() > 0 {
			out.WriteByte('\n')
		}
		out.WriteString(txt)
	}
	return out.String(), nil
}

// Collect executes one native Go collection action; unsupported actions return ErrUnsupportedAction.
func (c *NativeClient) Collect(ctx context.Context, action string, args map[string]any) ([]RawRow, error) {
	switch action {
	case "sse_suspensions":
		return c.sseSuspensions(ctx, args)
	case "announcements":
		return c.cninfoAnnouncements(ctx, args)
	case "macro_cpi_bls":
		return c.macroCPIBLS(ctx)
	case "domestic_metals":
		return c.domesticMetals(ctx)
	case "daily":
		return c.eastMoneyKLine(ctx, args, "101")
	case "minute":
		period := rowString(args, "period")
		if period != "15" && period != "60" {
			return nil, errors.New("不支持的分钟周期")
		}
		return c.eastMoneyKLine(ctx, args, period)
	case "daily_backup":
		return c.sinaDailyBackup(ctx, args)
	case "fund_nav":
		return c.eastMoneyFundNAV(ctx, args)
	case "etf_names":
		return c.eastMoneyFundNames(ctx)
	case "fundamentals":
		return c.eastMoneyFundamentals(ctx, args)
	case "master_sh":
		return c.sseMasterList(ctx)
	case "delist_sh":
		return c.sseDelistList(ctx)
	case "sge":
		return c.sgeDailyHistory(ctx, args)
	default:
		return nil, ErrUnsupportedAction
	}
}

func (c *NativeClient) doGet(ctx context.Context, rawURL string, headers map[string]string, maxBytes int64, allowRedirect bool) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := c.HTTP
	if !allowRedirect {
		cp := *client
		cp.CheckRedirect = func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}
		client = &cp
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	if maxBytes <= 0 {
		maxBytes = 16 * 1024 * 1024
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if int64(len(data)) > maxBytes {
		return nil, resp.StatusCode, errors.New("响应体超过读取上限")
	}
	return data, resp.StatusCode, nil
}

func (c *NativeClient) sseSuspensions(ctx context.Context, args map[string]any) ([]RawRow, error) {
	start := rowString(args, "start")
	end := rowString(args, "end")
	rows := make([]RawRow, 0)
	for page := 1; page <= 5; page++ {
		q := url.Values{
			"isPagination":       {"true"},
			"sqlId":              {"GW_PL_JYTS_TFPXX"},
			"pageHelp.pageSize":  {"100"},
			"startStopDate":      {start},
			"endStopDate":        {end},
			"productCode":        {""},
			"keyWords":           {""},
			"pageHelp.pageNo":    {strconv.Itoa(page)},
			"pageHelp.beginPage": {strconv.Itoa(page)},
			"pageHelp.endPage":   {strconv.Itoa(page)},
			"pageHelp.cacheSize": {"1"},
		}
		raw, status, err := c.doGet(ctx, c.Endpoints.SSESoaURL+"?"+q.Encode(),
			map[string]string{"Referer": engine.SSEStatusURL}, 8*1024*1024, true)
		if err != nil {
			return nil, err
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("上交所停复牌查询状态码 %d", status)
		}
		var payload map[string]any
		if err := core.DecodeJSONUseNumber(raw, &payload); err != nil {
			return nil, errors.New("上交所停复牌查询返回格式有误")
		}
		if hasTruthySlice(payload["actionErrors"]) || hasTruthySlice(payload["fieldErrors"]) {
			return nil, errors.New("上交所停复牌查询返回格式有误")
		}
		resList, ok := payload["result"].([]any)
		if !ok {
			return nil, errors.New("上交所停复牌查询返回格式有误")
		}
		for _, item := range resList {
			if m, ok := item.(map[string]any); ok {
				rows = append(rows, RawRow(m))
			}
		}
		ph, _ := payload["pageHelp"].(map[string]any)
		pageCount := int(mustInt(ph["pageCount"]))
		if page >= pageCount {
			return rows, nil
		}
	}
	return nil, errors.New("上交所停复牌查询分页未完成")
}

var (
	reSixDigit      = regexp.MustCompile(`^\d{6}$`)
	reDigitsOnly    = regexp.MustCompile(`^[0-9]+$`)
	reCNInfoPDFPath = regexp.MustCompile(`^finalpage/\d{4}-\d{2}-\d{2}/[0-9]+\.[pP][dD][fF]$`)
)

func (c *NativeClient) cninfoAnnouncements(ctx context.Context, args map[string]any) ([]RawRow, error) {
	symbol := rowString(args, "symbol")
	if !reSixDigit.MatchString(symbol) {
		return nil, errors.New("巨潮资讯要求六位证券代码")
	}
	isFund := rowString(args, "asset_class") == "etf"
	startT, err1 := time.Parse("20060102", rowString(args, "start"))
	endT, err2 := time.Parse("20060102", rowString(args, "end"))
	if err1 != nil || err2 != nil {
		return nil, errors.New("巨潮资讯起止日期格式无效")
	}
	seDate := startT.Format("2006-01-02") + "~" + endT.Format("2006-01-02")

	indexFile := "szse_stock.json"
	if isFund {
		indexFile = "fund_stock.json"
	}
	idxRaw, status, err := c.doGet(ctx, c.Endpoints.CNInfoBase+"/new/data/"+indexFile,
		map[string]string{"Referer": engine.CNInfoNoticeURL}, 12*1024*1024, true)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("巨潮资讯证券清单请求失败 %d", status)
	}
	var idxPayload struct {
		StockList []struct {
			Code  string `json:"code"`
			OrgID string `json:"orgId"`
		} `json:"stockList"`
	}
	if err := json.Unmarshal(idxRaw, &idxPayload); err != nil {
		return nil, err
	}
	orgID := ""
	for _, s := range idxPayload.StockList {
		if s.Code == symbol {
			orgID = s.OrgID
			break
		}
	}
	if orgID == "" {
		return nil, errors.New("巨潮资讯未返回该证券的官方机构编号")
	}

	col := "szse"
	if isFund {
		col = "fund"
	}
	rawList := make([]map[string]any, 0)
	for page := 1; page <= 10; page++ {
		form := url.Values{
			"pageSize":   {"30"},
			"pageNum":    {strconv.Itoa(page)},
			"column":     {col},
			"tabName":    {"fulltext"},
			"stock":      {symbol + "," + orgID},
			"seDate":     {seDate},
			"isHLtitle":  {"false"},
			"plate":      {""},
			"searchkey":  {""},
			"secid":      {""},
			"category":   {""},
			"trade":      {""},
			"sortName":   {""},
			"sortType":   {""},
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoints.CNInfoBase+"/new/hisAnnouncement/query", strings.NewReader(form.Encode()))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Referer", engine.CNInfoNoticeURL)
		req.Header.Set("User-Agent", "Mozilla/5.0")
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return nil, err
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("巨潮资讯公告查询失败 %d", resp.StatusCode)
		}
		var pl map[string]any
		if err := core.DecodeJSONUseNumber(body, &pl); err != nil {
			return nil, err
		}
		total := int(mustInt(pl["totalAnnouncement"]))
		if total == 0 {
			break
		}
		ann, ok := pl["announcements"].([]any)
		if !ok || len(ann) == 0 {
			return nil, errors.New("巨潮资讯公告分页不完整")
		}
		for _, a := range ann {
			if m, ok := a.(map[string]any); ok {
				rawList = append(rawList, m)
			}
		}
		if page*30 >= total {
			break
		}
		if page == 10 {
			return nil, errors.New("巨潮资讯公告分页超过单次采集上限")
		}
	}

	out := make([]RawRow, 0, len(rawList))
	for _, row := range rawList {
		if rowString(row, "secCode") != symbol || rowString(row, "orgId") != orgID {
			continue
		}
		title := html.UnescapeString(rowString(row, "announcementTitle"))
		noticeID := rowString(row, "announcementId")
		if title == "" || !reDigitsOnly.MatchString(noticeID) {
			continue
		}
		ms := mustInt(row["announcementTime"])
		pubTime := time.UnixMilli(ms).In(core.ShanghaiTZ)
		pubStr := pubTime.Format("2006-01-02 15:04:05")
		noticeURL := fmt.Sprintf("https://www.cninfo.com.cn/new/disclosure/detail?stockCode=%s&announcementId=%s&orgId=%s&announcementTime=%s",
			symbol, noticeID, orgID, pubStr)
		item := RawRow{
			"代码":   symbol,
			"公告标题": title,
			"公告链接": noticeURL,
			"公告时间": pubStr,
		}
		att := strings.TrimLeft(rowString(row, "adjunctUrl"), "/")
		if engine.NoticeKeywordRe.MatchString(title) && reCNInfoPDFPath.MatchString(att) {
			attPublicURL := "https://static.cninfo.com.cn/" + att
			attFetchURL := strings.TrimRight(c.Endpoints.CNInfoStatic, "/") + "/" + att
			item["附件链接"] = attPublicURL
			pdfBytes, status, err := c.doGet(ctx, attFetchURL, map[string]string{"Referer": engine.CNInfoNoticeURL}, 3*1024*1024, false)
			if err != nil || status != http.StatusOK || !bytes.HasPrefix(pdfBytes, []byte("%PDF-")) {
				item["status_read_error"] = true
			} else if c.ExtractPDF != nil {
				txt, pdfErr := c.ExtractPDF(pdfBytes)
				if pdfErr != nil {
					item["status_read_error"] = true
				} else {
					item["trading_events"] = engine.DocumentEvents(symbol, txt)
				}
			}
		}
		out = append(out, item)
	}
	return out, nil
}

var (
	reBLSMonth = regexp.MustCompile(`^M(0[1-9]|1[0-2])$`)
	reBLSYear  = regexp.MustCompile(`^[0-9]{4}$`)
)

func (c *NativeClient) macroCPIBLS(ctx context.Context) ([]RawRow, error) {
	raw, status, err := c.doGet(ctx, c.Endpoints.BLSCPIURL, nil, 4*1024*1024, true)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("BLS CPI 请求失败 %d", status)
	}
	var payload struct {
		Status  string `json:"status"`
		Results struct {
			Series []struct {
				SeriesID string `json:"seriesID"`
				Data     []struct {
					Year   string `json:"year"`
					Period string `json:"period"`
					Value  string `json:"value"`
				} `json:"data"`
			} `json:"series"`
		} `json:"Results"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, err
	}
	if payload.Status != "REQUEST_SUCCEEDED" || len(payload.Results.Series) != 1 || payload.Results.Series[0].SeriesID != BLSCPISeries {
		return nil, errors.New("BLS 未返回预期 CPI 序列")
	}
	rows := make([]RawRow, 0)
	for _, d := range payload.Results.Series[0].Data {
		if !reBLSMonth.MatchString(d.Period) || !reBLSYear.MatchString(d.Year) {
			continue
		}
		val, err := strconv.ParseFloat(d.Value, 64)
		if err != nil || !isFinite(val) || val <= 0 {
			continue
		}
		rows = append(rows, RawRow{
			"日期": fmt.Sprintf("%s-%s-01", d.Year, d.Period[1:]),
			"指标": "美国 CPI-U 总指数（未季调）",
			"单位": "指数点",
			"今值": val,
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rowString(rows[i], "日期") < rowString(rows[j], "日期") })
	if len(rows) > 12 {
		rows = rows[len(rows)-12:]
	}
	return rows, nil
}

var (
	reSinaMetal  = regexp.MustCompile(`hq_str_nf_(AU0|AG0)="([^"]+)"`)
	reTime6      = regexp.MustCompile(`^\d{6}$`)
	reDateISO    = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

func decodeGBKOrUTF8(raw []byte) string {
	// Sina hq endpoints return GB18030; convert cleanly if not valid UTF-8.
	decoded, _, err := transform.Bytes(simplifiedchinese.GB18030.NewDecoder(), raw)
	if err == nil && len(decoded) > 0 {
		return string(decoded)
	}
	return string(raw)
}

func (c *NativeClient) domesticMetals(ctx context.Context) ([]RawRow, error) {
	raw, status, err := c.doGet(ctx, strings.TrimRight(c.Endpoints.SinaHQBase, "/")+"/?list=nf_AU0,nf_AG0",
		map[string]string{"Referer": "https://finance.sina.com.cn/"}, 1024*1024, true)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("新浪国内期货请求失败 %d", status)
	}
	text := decodeGBKOrUTF8(raw)
	matches := reSinaMetal.FindAllStringSubmatch(text, -1)
	out := make([]RawRow, 0, len(matches))
	for _, m := range matches {
		cells := strings.Split(m[2], ",")
		if len(cells) < 18 || !reTime6.MatchString(cells[1]) || !reDateISO.MatchString(cells[17]) {
			return nil, errors.New("国内期货字段、报价日期或时间无效")
		}
		price, err := strconv.ParseFloat(cells[8], 64)
		if err != nil || !isFinite(price) || price <= 0 {
			return nil, errors.New("国内期货价格无效")
		}
		qt := cells[1][:2] + ":" + cells[1][2:4] + ":" + cells[1][4:]
		out = append(out, RawRow{
			"名称":  cells[0],
			"最新价": price,
			"日期":  cells[17],
			"时间":  qt,
		})
	}
	return out, nil
}

func eastMoneySecID(market, symbol string) (string, error) {
	switch market {
	case "SH":
		return "1." + symbol, nil
	case "SZ":
		return "0." + symbol, nil
	case "HK":
		padded := symbol
		for len(padded) < 5 {
			padded = "0" + padded
		}
		return "116." + padded, nil
	default:
		return "", ErrUnsupportedAction
	}
}

func (c *NativeClient) eastMoneyKLine(ctx context.Context, args map[string]any, klt string) ([]RawRow, error) {
	market := rowString(args, "market")
	symbol := rowString(args, "symbol")
	secid, err := eastMoneySecID(market, symbol)
	if err != nil {
		return nil, err
	}
	q := url.Values{
		"fields1": {"f1,f2,f3,f4,f5,f6"},
		"fields2": {"f51,f52,f53,f54,f55,f56,f57"},
		"ut":      {"7eea3edcaed734bea9cbfc24409ed989"},
		"klt":     {klt},
		"fqt":     {"0"},
		"secid":   {secid},
		"beg":     {rowString(args, "start")},
		"end":     {rowString(args, "end")},
	}
	if q.Get("beg") == "" {
		q.Set("beg", "20200101")
	}
	if q.Get("end") == "" {
		q.Set("end", "20500101")
	}
	raw, status, err := c.doGet(ctx, c.Endpoints.EastMoneyKLine+"?"+q.Encode(),
		map[string]string{"Referer": "https://quote.eastmoney.com/"}, 8*1024*1024, true)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("东方财富 K 线请求失败 %d", status)
	}
	var payload struct {
		Data *struct {
			KLines []string `json:"klines"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Data == nil {
		return nil, errors.New("东方财富 K 线无返回数据")
	}
	rows := make([]RawRow, 0, len(payload.Data.KLines))
	for _, line := range payload.Data.KLines {
		parts := strings.Split(line, ",")
		if len(parts) < 7 {
			continue
		}
		o, e1 := strconv.ParseFloat(parts[1], 64)
		cl, e2 := strconv.ParseFloat(parts[2], 64)
		h, e3 := strconv.ParseFloat(parts[3], 64)
		l, e4 := strconv.ParseFloat(parts[4], 64)
		v, e5 := strconv.ParseFloat(parts[5], 64)
		amt, e6 := strconv.ParseFloat(parts[6], 64)
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil || e5 != nil || e6 != nil {
			continue
		}
		rows = append(rows, RawRow{
			"日期":  parts[0],
			"开盘":  o,
			"收盘":  cl,
			"最高":  h,
			"最低":  l,
			"成交量": v,
			"成交额": amt,
		})
	}
	return rows, nil
}

func (c *NativeClient) sinaDailyBackup(ctx context.Context, args map[string]any) ([]RawRow, error) {
	market := strings.ToLower(rowString(args, "market"))
	symbol := rowString(args, "symbol")
	if market != "sh" && market != "sz" {
		return nil, ErrUnsupportedAction
	}
	q := url.Values{
		"symbol":  {market + symbol},
		"scale":   {"240"},
		"ma":      {"no"},
		"datalen": {"1000"},
	}
	raw, status, err := c.doGet(ctx, c.Endpoints.SinaKLineURL+"?"+q.Encode(),
		map[string]string{"Referer": "https://finance.sina.com.cn/"}, 8*1024*1024, true)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("新浪备用日线请求失败 %d", status)
	}
	var items []struct {
		Day    string `json:"day"`
		Open   string `json:"open"`
		High   string `json:"high"`
		Low    string `json:"low"`
		Close  string `json:"close"`
		Volume string `json:"volume"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, errors.New("新浪备用日线返回格式有误")
	}
	rows := make([]RawRow, 0, len(items))
	for _, it := range items {
		rows = append(rows, RawRow{
			"day":    it.Day,
			"open":   it.Open,
			"high":   it.High,
			"low":    it.Low,
			"close":  it.Close,
			"volume": it.Volume,
		})
	}
	return rows, nil
}

func (c *NativeClient) eastMoneyFundNAV(ctx context.Context, args map[string]any) ([]RawRow, error) {
	symbol := rowString(args, "symbol")
	if !reSixDigit.MatchString(symbol) {
		return nil, errors.New("基金代码须为六位数字")
	}
	q := url.Values{
		"fundCode":  {symbol},
		"pageIndex": {"1"},
		"pageSize":  {"5"},
	}
	raw, status, err := c.doGet(ctx, c.Endpoints.EastMoneyFund+"?"+q.Encode(),
		map[string]string{"Referer": "https://fundf10.eastmoney.com/"}, 2*1024*1024, true)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("东方财富基金净值请求失败 %d", status)
	}
	var payload struct {
		Data *struct {
			LSJZList []struct {
				FSRQ string `json:"FSRQ"`
				DWJZ string `json:"DWJZ"`
			} `json:"LSJZList"`
		} `json:"Data"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.Data == nil {
		return nil, errors.New("东方财富基金净值返回格式有误")
	}
	rows := make([]RawRow, 0, len(payload.Data.LSJZList))
	for _, r := range payload.Data.LSJZList {
		if r.FSRQ == "" || r.DWJZ == "" {
			continue
		}
		rows = append(rows, RawRow{"净值日期": r.FSRQ, "单位净值": r.DWJZ})
	}
	return rows, nil
}

func (c *NativeClient) eastMoneyFundNames(ctx context.Context) ([]RawRow, error) {
	raw, status, err := c.doGet(ctx, c.Endpoints.FundListJSURL,
		map[string]string{"Referer": "https://fund.eastmoney.com/"}, 16*1024*1024, true)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("基金名称清单请求失败 %d", status)
	}
	text := string(raw)
	l := strings.IndexByte(text, '[')
	r := strings.LastIndexByte(text, ']')
	if l < 0 || r <= l {
		return nil, errors.New("基金名称清单格式异常")
	}
	var arr [][]string
	if err := json.Unmarshal([]byte(text[l:r+1]), &arr); err != nil {
		return nil, err
	}
	rows := make([]RawRow, 0, len(arr))
	for _, item := range arr {
		if len(item) >= 3 && item[0] != "" && item[2] != "" {
			rows = append(rows, RawRow{"代码": item[0], "名称": item[2]})
		}
	}
	return rows, nil
}

func (c *NativeClient) eastMoneyFundamentals(ctx context.Context, args map[string]any) ([]RawRow, error) {
	symbol := rowString(args, "symbol")
	if !reSixDigit.MatchString(symbol) {
		return nil, errors.New("证券代码须为六位数字")
	}
	prefix := "0."
	if strings.HasPrefix(symbol, "6") || strings.HasPrefix(symbol, "9") {
		prefix = "1."
	}
	q := url.Values{
		"ut":     {"fa5fd1943c7b386f172d6893dbfba10b"},
		"invt":   {"2"},
		"fltt":   {"2"},
		"fields": {"f57,f58,f84,f85,f116,f117,f127,f189"},
		"secid":  {prefix + symbol},
	}
	raw, status, err := c.doGet(ctx, c.Endpoints.EastMoneyStock+"?"+q.Encode(),
		map[string]string{"Referer": "https://quote.eastmoney.com/"}, 2*1024*1024, true)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("东方财富证券概况请求失败 %d", status)
	}
	var payload struct {
		Data map[string]any `json:"data"`
	}
	if err := core.DecodeJSONUseNumber(raw, &payload); err != nil || payload.Data == nil {
		return nil, errors.New("东方财富证券概况无数据")
	}
	mapping := []struct{ field, label string }{
		{"f127", "行业"},
		{"f189", "上市时间"},
		{"f116", "总市值"},
		{"f117", "流通市值"},
		{"f84", "总股本"},
		{"f85", "流通股"},
	}
	rows := make([]RawRow, 0, len(mapping))
	for _, m := range mapping {
		if v := rowString(RawRow(payload.Data), m.field); v != "" && v != "-" {
			rows = append(rows, RawRow{"item": m.label, "value": v})
		}
	}
	return rows, nil
}

func (c *NativeClient) sseMasterList(ctx context.Context) ([]RawRow, error) {
	rows := make([]RawRow, 0)
	for _, stockType := range []string{"1", "8"} { // 1=主板A股, 8=科创板
		q := url.Values{
			"sqlId":              {"COMMON_SSE_CP_GPJCTPZ_GPLB_GP_L"},
			"STOCK_TYPE":         {stockType},
			"STAT_STATUS":        {"2,4,5,7,8"},
			"isPagination":       {"false"},
			"pageHelp.pageSize":  {"5000"},
		}
		raw, status, err := c.doGet(ctx, c.Endpoints.SSESoaURL+"?"+q.Encode(),
			map[string]string{"Referer": "https://www.sse.com.cn/assortment/stock/list/share/"}, 16*1024*1024, true)
		if err != nil || status != http.StatusOK {
			return nil, ErrUnsupportedAction
		}
		var payload map[string]any
		if err := core.DecodeJSONUseNumber(raw, &payload); err != nil {
			return nil, ErrUnsupportedAction
		}
		resList, ok := payload["result"].([]any)
		if !ok {
			return nil, ErrUnsupportedAction
		}
		for _, it := range resList {
			m, ok := it.(map[string]any)
			if !ok {
				continue
			}
			code := rowString(RawRow(m), "A_STOCK_CODE", "SECURITY_CODE_A", "COMPANY_CODE")
			name := rowString(RawRow(m), "SECURITY_ABBR_A", "COMPANY_ABBR")
			listed := rowString(RawRow(m), "LIST_DATE", "LISTING_DATE")
			if code != "" && name != "" {
				rows = append(rows, RawRow{"证券代码": code, "证券简称": name, "上市日期": listed})
			}
		}
	}
	return rows, nil
}

func (c *NativeClient) sseDelistList(ctx context.Context) ([]RawRow, error) {
	q := url.Values{
		"sqlId":        {"COMMON_SSE_ZQPZ_GPLB_ZZSS_L"},
		"isPagination": {"false"},
	}
	raw, status, err := c.doGet(ctx, c.Endpoints.SSESoaURL+"?"+q.Encode(),
		map[string]string{"Referer": "https://www.sse.com.cn/assortment/stock/list/delisting/"}, 8*1024*1024, true)
	if err != nil || status != http.StatusOK {
		return nil, ErrUnsupportedAction
	}
	var payload map[string]any
	if err := core.DecodeJSONUseNumber(raw, &payload); err != nil {
		return nil, ErrUnsupportedAction
	}
	resList, ok := payload["result"].([]any)
	if !ok {
		return nil, ErrUnsupportedAction
	}
	rows := make([]RawRow, 0, len(resList))
	for _, it := range resList {
		m, ok := it.(map[string]any)
		if !ok {
			continue
		}
		rows = append(rows, RawRow{
			"公司代码":   rowString(RawRow(m), "COMPANY_CODE", "SECURITY_CODE_A"),
			"公司简称":   rowString(RawRow(m), "COMPANY_ABBR", "SECURITY_ABBR_A"),
			"暂停上市日期": rowString(RawRow(m), "CHANGE_DATE", "DELIST_DATE"),
		})
	}
	return rows, nil
}

func (c *NativeClient) sgeDailyHistory(ctx context.Context, args map[string]any) ([]RawRow, error) {
	symbol := rowString(args, "symbol")
	if symbol == "" {
		return nil, errors.New("缺少上金所合约代码")
	}
	form := url.Values{"instid": {symbol}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.Endpoints.SGEQuoteURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", SGEHistoryURL)
	req.Header.Set("User-Agent", "Mozilla/5.0")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 8*1024*1024))
	_ = resp.Body.Close()
	if readErr != nil || resp.StatusCode != http.StatusOK {
		return nil, ErrUnsupportedAction
	}
	var payload struct {
		Time [][]any `json:"time"`
	}
	if err := core.DecodeJSONUseNumber(body, &payload); err != nil || len(payload.Time) == 0 {
		return nil, ErrUnsupportedAction
	}
	rows := make([]RawRow, 0, len(payload.Time))
	for _, entry := range payload.Time {
		if len(entry) < 5 {
			continue
		}
		day, _ := entry[0].(string)
		closeVal, ok := rowFloat(RawRow{"v": entry[2]}, "v")
		if day != "" && ok && isFinite(closeVal) && closeVal > 0 {
			rows = append(rows, RawRow{"date": day, "close": closeVal})
		}
	}
	return rows, nil
}

func hasTruthySlice(v any) bool {
	if s, ok := v.([]any); ok && len(s) > 0 {
		return true
	}
	if m, ok := v.(map[string]any); ok && len(m) > 0 {
		return true
	}
	return false
}

func mustInt(v any) int64 {
	switch x := v.(type) {
	case int:
		return int64(x)
	case int64:
		return x
	case float64:
		return int64(x)
	case json.Number:
		i, _ := x.Int64()
		return i
	case string:
		i, _ := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return i
	default:
		return 0
	}
}
