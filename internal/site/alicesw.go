package site

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/guohuiyuan/go-novel-dl/internal/config"
	"github.com/guohuiyuan/go-novel-dl/internal/model"
)

var (
	// 新版站点域名
	aliceswNewHostRe = regexp.MustCompile(`^alicesw(\d+)?\.(?:com|homes|tw|quest)$`)

	// API 端点正则
	aliceswAPIBookRe     = regexp.MustCompile(`/api/v1/books/(\d+)`)
	aliceswAPIChaptersRe = regexp.MustCompile(`/api/v1/books/(\d+)/chapters`)
)

// 新版 API 基础 URL
const aliceswNewBaseURL = "https://www.alicesw.com"

const (
	aliceswNewTokenPrefix = "B3wlP9Tzo$0RIdlvX&^sg30^0&feAox%"
	aliceswNewTokenSuffix = "Rs4qM7mGrQ6aTMr8HHvv3WikTcY&kW8R"
)

type aliceswNewSite struct {
	cfg    config.ResolvedSiteConfig
	client *http.Client
	base   string

	// 章节请求串行化
	chapterMu     sync.Mutex
	lastChapterAt time.Time
}

var aliceswNewChapterMinInterval = 3 * time.Second

// API 响应结构
type aliceswAPIResponse struct {
	Code int             `json:"code"`
	Msg  string          `json:"message"`
	Data json.RawMessage `json:"data"`
}

type aliceswAPIBook struct {
	ID       int    `json:"id"`
	BookNo   int    `json:"book_no"`
	Title    string `json:"title"`
	AuthorNo int    `json:"author_no"`
	Author   *struct {
		PenName string `json:"pen_name"`
		UserNo  int    `json:"user_no"`
	} `json:"author"`
	CategoryID int `json:"category_id"`
	Category   *struct {
		Name string `json:"name"`
	} `json:"category"`
	ChapterCount  int    `json:"chapter_count"`
	WordCount     int    `json:"word_count"`
	ViewCount     int    `json:"view_count"`
	FavoriteCount int    `json:"favorite_count"`
	Synopsis      string `json:"synopsis"`
	CoverURL      string `json:"cover_url"`
	ContentRating string `json:"content_rating"`
	Is18Plus      bool   `json:"is_18plus"`
	IsOriginal    bool   `json:"is_original"`
	IsImported    bool   `json:"is_imported"`
	Status        string `json:"status"`
	PublishStatus string `json:"publish_status"`
	LastChapterAt string `json:"last_chapter_at"`
	Tags          []struct {
		Name string `json:"name"`
	} `json:"tags"`
	FreeChapterCount int  `json:"free_chapter_count"`
	HasPaidChapters  bool `json:"has_paid_chapters"`
}

type aliceswAPIChapter struct {
	ChapterNo     int64  `json:"chapter_no"`
	ChapterNumber int    `json:"chapter_number"`
	DisplayNumber int    `json:"display_number"`
	DisplayTitle  string `json:"display_title"`
	Title         string `json:"title"`
	IsFree        bool   `json:"is_free"`
	IsUnlocked    bool   `json:"is_unlocked"`
	WordCount     int    `json:"word_count"`
	PublishedAt   string `json:"published_at"`
	Status        string `json:"status"`
	UnlockPrice   int    `json:"unlock_price"`
	VolumeID      int    `json:"volume_id"`
}

type aliceswAPIChaptersResponse struct {
	Chapters []aliceswAPIChapter `json:"chapters"`
}

type aliceswAPISearchItem struct {
	ID             int      `json:"id"`
	BookNo         int      `json:"book_no"`
	Title          string   `json:"title"`
	AuthorName     string   `json:"author_name"`
	OriginalAuthor string   `json:"original_author"`
	CategoryID     int      `json:"category_id"`
	ChapterCount   int      `json:"chapter_count"`
	WordCount      int      `json:"word_count"`
	ViewCount      int      `json:"view_count"`
	FavoriteCount  int      `json:"favorite_count"`
	Synopsis       string   `json:"synopsis"`
	Tags           []string `json:"tags"`
	Is18Plus       bool     `json:"is_18plus"`
	IsFinished     bool     `json:"is_finished"`
	IsFree         bool     `json:"is_free"`
	ContentRating  string   `json:"content_rating"`
	CoverURL       string   `json:"cover_url"`
	CoverR18       bool     `json:"cover_r18"`
	LastChapterAt  string   `json:"last_chapter_at"`
}

type aliceswAPISearchResponse struct {
	Items      []aliceswAPISearchItem `json:"items"`
	MaxPage    int                    `json:"max_page"`
	Page       int                    `json:"page"`
	PageSize   int                    `json:"page_size"`
	Total      int                    `json:"total"`
	TotalPages int                    `json:"total_pages"`
}

func NewAliceswNewSite(cfg config.ResolvedSiteConfig) *aliceswNewSite {
	timeout := 20 * time.Second
	if cfg.General.Timeout > 0 {
		configured := time.Duration(cfg.General.Timeout * float64(time.Second))
		if configured > timeout {
			timeout = configured
		}
	}
	client := newSiteHTTPClient(timeout, siteHTTPClientOptions{Direct: true})
	return &aliceswNewSite{
		cfg:    cfg,
		client: client,
		base:   aliceswNewBaseURL,
	}
}

func (s *aliceswNewSite) Key() string         { return "alicesw" }
func (s *aliceswNewSite) DisplayName() string { return "爱丽丝书屋 (新版)" }
func (s *aliceswNewSite) Capabilities() Capabilities {
	return Capabilities{Download: true, Search: true, Login: false}
}

func (s *aliceswNewSite) ResolveURL(rawURL string) (*ResolvedURL, bool) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, false
	}
	host := strings.ToLower(strings.TrimPrefix(parsed.Host, "www."))
	if !aliceswNewHostRe.MatchString(host) {
		return nil, false
	}

	// 匹配新版 URL 格式
	// /books/{book_no} - 书籍详情页
	// /read/{chapter_no} - 阅读页
	if strings.HasPrefix(parsed.Path, "/books/") {
		parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		if len(parts) >= 2 {
			return &ResolvedURL{
				SiteKey:   s.Key(),
				BookID:    parts[1], // book_no
				Canonical: s.base + parsed.Path,
			}, true
		}
	}
	if strings.HasPrefix(parsed.Path, "/read/") {
		parts := strings.Split(strings.Trim(parsed.Path, "/"), "/")
		if len(parts) >= 2 {
			chapterNo := parts[1]
			// 需要先解析章节页获取 book_id
			return &ResolvedURL{
				SiteKey:   s.Key(),
				BookID:    "", // 将在 DownloadPlan 中解析
				ChapterID: chapterNo,
				Canonical: s.base + parsed.Path,
			}, true
		}
	}
	return nil, false
}

func (s *aliceswNewSite) waitChapterSlot(ctx context.Context) error {
	s.chapterMu.Lock()
	defer s.chapterMu.Unlock()
	interval := time.Duration(s.cfg.General.RequestInterval * float64(time.Second))
	if interval < aliceswNewChapterMinInterval {
		interval = aliceswNewChapterMinInterval
	}
	if wait := interval - time.Since(s.lastChapterAt); wait > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
	s.lastChapterAt = time.Now()
	return nil
}

func (s *aliceswNewSite) doAPIRequest(ctx context.Context, path string, query url.Values, result interface{}) error {
	reqURL := s.base + path
	if len(query) > 0 {
		reqURL += "?" + query.Encode()
	}

	req, err := http.NewRequestWithContext(ctx, "GET", reqURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Referer", s.base+"/")

	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("API request failed: %s", resp.Status)
	}

	var apiResp aliceswAPIResponse
	if err := json.NewDecoder(resp.Body).Decode(&apiResp); err != nil {
		return err
	}

	if apiResp.Code != 0 && apiResp.Code != 200 {
		return fmt.Errorf("API error: code=%d, msg=%s", apiResp.Code, apiResp.Msg)
	}

	if result != nil {
		return json.Unmarshal(apiResp.Data, result)
	}
	return nil
}

// Search 搜索小说
func (s *aliceswNewSite) Search(ctx context.Context, keyword string, limit int) ([]model.SearchResult, error) {
	query := url.Values{}
	query.Set("q", keyword)
	query.Set("page_size", fmt.Sprintf("%d", limit))
	query.Set("page", "1")

	var searchResp aliceswAPISearchResponse
	if err := s.doAPIRequest(ctx, "/api/v1/search", query, &searchResp); err != nil {
		return nil, err
	}

	results := make([]model.SearchResult, 0, len(searchResp.Items))
	for _, item := range searchResp.Items {
		author := item.AuthorName
		if author == "" {
			author = item.OriginalAuthor
		}
		if author == "" {
			author = "未知"
		}

		results = append(results, model.SearchResult{
			Site:        s.Key(),
			BookID:      fmt.Sprintf("%d", item.ID), // 使用内部 ID
			Title:       item.Title,
			Author:      author,
			Description: item.Synopsis,
			URL:         fmt.Sprintf("%s/books/%d", s.base, item.BookNo),
		})
	}
	return results, nil
}

// DownloadPlan 获取书籍详情和章节列表
func (s *aliceswNewSite) DownloadPlan(ctx context.Context, ref model.BookRef) (*model.Book, error) {
	// ref.BookID 可能是 book_no (如 "933127") 或内部 id (如 "51453")
	// 先尝试作为内部 id 请求详情
	bookID := strings.TrimSpace(ref.BookID)
	if bookID == "" {
		return nil, fmt.Errorf("empty book id")
	}

	var book aliceswAPIBook
	if err := s.doAPIRequest(ctx, fmt.Sprintf("/api/v1/books/%s", bookID), nil, &book); err != nil {
		// 公开 URL 里的是 book_no，不是内部 id；详情接口只认内部 id。
		// 在书籍列表中按 book_no 换算内部 id 后重试。
		internalID, ferr := s.resolveBookNo(ctx, bookID)
		if ferr != nil {
			return nil, err
		}
		if err := s.doAPIRequest(ctx, fmt.Sprintf("/api/v1/books/%d", internalID), nil, &book); err != nil {
			return nil, err
		}
	}

	// 获取章节列表
	var apiChapters []aliceswAPIChapter
	if err := s.doAPIRequest(ctx, fmt.Sprintf("/api/v1/books/%d/chapters", book.ID), nil, &apiChapters); err != nil {
		return nil, err
	}

	// 构建 model.Book
	modelChapters := make([]model.Chapter, 0, len(apiChapters))
	for _, ch := range apiChapters {
		modelChapters = append(modelChapters, model.Chapter{
			ID:     fmt.Sprintf("%d", ch.ChapterNo), // 使用 chapter_no 作为 ID
			Title:  ch.Title,
			URL:    fmt.Sprintf("%s/read/%d", s.base, ch.ChapterNo),
			Order:  ch.ChapterNumber,
			Locked: !ch.IsFree && !ch.IsUnlocked,
		})
	}

	author := "未知"
	if book.Author != nil && book.Author.PenName != "" {
		author = book.Author.PenName
	}

	tags := make([]string, 0, len(book.Tags))
	for _, t := range book.Tags {
		tags = append(tags, t.Name)
	}

	coverURL := book.CoverURL
	if strings.HasPrefix(coverURL, "/") {
		coverURL = s.base + coverURL
	}

	return &model.Book{
		Site:        "alicesw",
		ID:          fmt.Sprintf("%d", book.ID), // 内部 ID
		Title:       book.Title,
		Author:      author,
		CoverURL:    coverURL,
		Description: book.Synopsis,
		Tags:        tags,
		Chapters:    modelChapters,
	}, nil
}

// resolveBookNo 把公开 book_no 换算为内部 id（列表接口分页扫描，上限 50 页）
func (s *aliceswNewSite) resolveBookNo(ctx context.Context, bookNo string) (int, error) {
	for page := 1; page <= 50; page++ {
		query := url.Values{}
		query.Set("page", fmt.Sprintf("%d", page))
		query.Set("page_size", "100")
		var resp struct {
			Books []aliceswAPIBook `json:"books"`
		}
		if err := s.doAPIRequest(ctx, "/api/v1/books", query, &resp); err != nil {
			return 0, err
		}
		if len(resp.Books) == 0 {
			break
		}
		for _, b := range resp.Books {
			if fmt.Sprintf("%d", b.BookNo) == bookNo {
				return b.ID, nil
			}
		}
	}
	return 0, fmt.Errorf("book_no %s not found in list", bookNo)
}

// FetchChapter 获取章节正文
// 注意：新版站点章节正文需要浏览器渲染，API 不直接返回
// 这里尝试从 Next.js 页面数据中提取，或返回错误提示用户使用浏览器
func (s *aliceswNewSite) FetchChapter(ctx context.Context, bookID string, chapter model.Chapter) (model.Chapter, error) {
	if err := s.waitChapterSlot(ctx); err != nil {
		return chapter, err
	}

	chapterNo := strings.TrimSpace(chapter.ID)
	if chapterNo == "" {
		return chapter, fmt.Errorf("empty chapter id")
	}

	// 先试章节 API（需 reader ticket 时会 403，再回退 HTML）
	var apiChapter struct {
		Content string `json:"content"`
		Title   string `json:"title"`
	}
	if err := s.doAPIRequest(ctx, "/api/v1/chapters/"+chapterNo, nil, &apiChapter); err == nil && strings.TrimSpace(apiChapter.Content) != "" {
		chapter.Content = apiChapter.Content
		chapter.Downloaded = true
		return chapter, nil
	}

	// 尝试请求章节页 HTML，从中提取 Next.js 数据
	chapterURL := fmt.Sprintf("%s/read/%s", s.base, chapterNo)
	req, err := http.NewRequestWithContext(ctx, "GET", chapterURL, nil)
	if err != nil {
		return chapter, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36")
	req.Header.Set("Accept", "text/html,application/xhtml+xml")
	req.Header.Set("Referer", s.base+"/")

	resp, err := s.client.Do(req)
	if err != nil {
		return chapter, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return chapter, fmt.Errorf("chapter page request failed: %s", resp.Status)
	}

	// 读取 HTML
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return chapter, err
	}
	htmlContent := string(body)

	// 尝试从 __NEXT_DATA__ 提取内容
	if content := extractNextDataContent(htmlContent); content != "" {
		chapter.Content = content
		chapter.Downloaded = true
		return chapter, nil
	}

	// 尝试从页面中提取可见文本
	if content := extractVisibleContent(htmlContent); content != "" {
		chapter.Content = content
		chapter.Downloaded = true
		return chapter, nil
	}

	// 无法提取，标记为需要浏览器渲染
	chapter.Content = "[正文需浏览器渲染，请在浏览器中打开章节页查看: " + chapterURL + "]"
	chapter.Downloaded = false
	return chapter, nil
}

// Download 完整下载流程
func (s *aliceswNewSite) Download(ctx context.Context, ref model.BookRef) (*model.Book, error) {
	book, err := s.DownloadPlan(ctx, ref)
	if err != nil {
		return nil, err
	}

	for i := range book.Chapters {
		if err := ctx.Err(); err != nil {
			return book, err
		}
		loaded, err := s.FetchChapter(ctx, ref.BookID, book.Chapters[i])
		if err != nil {
			return book, err
		}
		book.Chapters[i] = loaded
	}
	return book, nil
}

// 从 Next.js __NEXT_DATA__ 提取章节内容
func extractNextDataContent(html string) string {
	// 查找 <script id="__NEXT_DATA__" type="application/json">...</script>
	re := regexp.MustCompile(`<script[^>]*id="__NEXT_DATA__"[^>]*type="application/json"[^>]*>([^<]+)</script>`)
	matches := re.FindStringSubmatch(html)
	if len(matches) < 2 {
		return ""
	}

	var data map[string]interface{}
	if err := json.Unmarshal([]byte(matches[1]), &data); err != nil {
		return ""
	}

	// 遍历查找章节内容
	return findContentInNextData(data)
}

func findContentInNextData(data map[string]interface{}) string {
	for _, v := range data {
		switch val := v.(type) {
		case string:
			if strings.Contains(val, "章节") || strings.Contains(val, "content") || len(val) > 200 {
				// 可能是章节内容
				if !strings.HasPrefix(val, "http") && !strings.HasPrefix(val, "/") {
					return val
				}
			}
		case map[string]interface{}:
			if content := findContentInNextData(val); content != "" {
				return content
			}
		case []interface{}:
			for _, item := range val {
				if m, ok := item.(map[string]interface{}); ok {
					if content := findContentInNextData(m); content != "" {
						return content
					}
				}
			}
		}
	}
	return ""
}

// 从 HTML 中提取可见文本内容
func extractVisibleContent(html string) string {
	// 简单的 HTML 标签清理
	re := regexp.MustCompile(`<script[^>]*>.*?</script>|<style[^>]*>.*?</style>`)
	cleaned := re.ReplaceAllString(html, "")

	// 移除标签
	re = regexp.MustCompile(`<[^>]+>`)
	cleaned = re.ReplaceAllString(cleaned, "\n")

	// 清理空白
	lines := strings.Split(cleaned, "\n")
	var contentLines []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if len(line) > 20 && !strings.HasPrefix(line, "http") {
			contentLines = append(contentLines, line)
		}
	}

	if len(contentLines) > 5 {
		return strings.Join(contentLines, "\n")
	}
	return ""
}
