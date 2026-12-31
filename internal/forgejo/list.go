package forgejo

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"strconv"
	"strings"
)

const (
	// maxPageSize is the default largest page of Forgejo.
	maxPageSize = 50
	// maxListPages stops a list that does not end.
	maxListPages = 10000
)

// endpoint is the route of a request that has one reply.
type endpoint string

// listEndpoint is the route of a list with pages. It is a different type, so
// that only getPage can read it: without "page", Forgejo ignores "limit" and
// sends all rows.
type listEndpoint string

// buildPath puts the parameters into the template, in their order.
func buildPath(template string, params ...string) (string, error) {
	parts := strings.Split(strings.TrimPrefix(template, "/"), "/")
	for i, part := range parts {
		if !strings.HasPrefix(part, "{") {
			continue
		}
		if len(params) == 0 {
			return "", fmt.Errorf("%s: a parameter is absent", template)
		}
		// These names would change the path.
		if params[0] == "" || params[0] == "." || params[0] == ".." {
			return "", fmt.Errorf("%s: %q is not a name", template, params[0])
		}
		parts[i], params = url.PathEscape(params[0]), params[1:]
	}
	if len(params) != 0 {
		return "", fmt.Errorf("%s: too many parameters", template)
	}
	return strings.Join(parts, "/"), nil
}

// getJSON reads an endpoint that has one reply.
func (c *Client) getJSON(ctx context.Context, e endpoint, out any, params ...string) error {
	path, err := buildPath(string(e), params...)
	if err != nil {
		return err
	}
	rep, err := c.getReply(ctx, request{route: string(e), path: path})
	if err != nil {
		return err
	}
	return decode(rep, path, out)
}

// getPage reads one page. It is the only way to read a list, and it always sends
// "page" and "limit".
func (c *Client) getPage(
	ctx context.Context, e listEndpoint, page, limit int, query url.Values, params ...string,
) (reply, string, error) {
	path, err := buildPath(string(e), params...)
	if err != nil {
		return reply{}, "", err
	}
	withPage := url.Values{}
	maps.Copy(withPage, query)
	withPage.Set("page", strconv.Itoa(max(page, 1)))
	withPage.Set("limit", strconv.Itoa(max(limit, 1)))
	rep, err := c.getReply(ctx, request{route: string(e), path: path, query: withPage})
	return rep, path, err
}

// PageSize is the largest page that Forgejo gives: max_response_items, but not
// more than 50. The client reads the setting one time. If it cannot, it uses 50
// and tries again at the next call.
func (c *Client) PageSize(ctx context.Context) int {
	if n := c.itemsLimit.Load(); n > 0 {
		return int(n)
	}
	settings, err := c.Settings(ctx)
	if err != nil || settings.MaxResponseItems <= 0 {
		return maxPageSize
	}
	n := min(settings.MaxResponseItems, maxPageSize)
	c.itemsLimit.Store(int64(n))
	return n
}

// decodeArray reads a reply that is a list. Forgejo sends null for some empty
// lists, which gives a nil slice.
func decodeArray[T any](body []byte) ([]T, error) {
	var items []T
	err := json.Unmarshal(body, &items)
	return items, err //nolint:wrapcheck // listAll adds the path.
}

// listAll reads all pages of a list. A list can change between two pages, so it
// keeps only the first item for each key. A duplicate shows that the order
// moved, and then an item can also be absent. Thus it reads such a list one more
// time. Forgejo sorts runners by the time of the last contact, so this is
// normal for more than one page of runners.
func listAll[T any, K comparable](
	ctx context.Context, c *Client, e listEndpoint, query url.Values,
	decodeItems func([]byte) ([]T, error), key func(T) K, params ...string,
) ([]T, error) {
	size := c.PageSize(ctx)
	seen := map[K]bool{}
	var all []T

	// pass reads the list one time and adds the new items to all.
	pass := func() (moved bool, total int, err error) {
		// full is the number of items of a page that is not the last one.
		full := size
		read := 0
		inPass := map[K]bool{}
		for page := 1; page <= c.maxPages; page++ {
			rep, path, err := c.getPage(ctx, e, page, size, query, params...)
			if err != nil {
				return false, 0, err
			}
			items, err := decodeItems(rep.body)
			if err != nil {
				return false, 0, fmt.Errorf("GET /%s: decode the reply: %w", path, err)
			}
			newInPass := 0
			for _, item := range items {
				k := key(item)
				if inPass[k] {
					moved = true
					continue
				}
				inPass[k] = true
				newInPass++
				if !seen[k] {
					seen[k] = true
					all = append(all, item)
				}
			}
			read += newInPass
			total, hasTotal := totalCount(rep)
			// The server can have a lower limit than the client knows.
			if page == 1 && hasTotal && len(items) < full && len(items) < total {
				full = len(items)
			}
			// A page with no new item also stops a server that ignores "page".
			if newInPass == 0 || len(items) < full || hasTotal && read >= total {
				return moved, total, nil
			}
		}
		return false, 0, fmt.Errorf("%s: the list has more than %d pages", e, c.maxPages)
	}

	moved, total, err := pass()
	if err == nil && moved && len(all) < total {
		_, _, err = pass()
	}
	if err != nil {
		return nil, err
	}
	return all, nil
}

func totalCount(rep reply) (int, bool) {
	total, err := strconv.Atoi(rep.header.Get("X-Total-Count"))
	return total, err == nil
}
