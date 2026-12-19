package caldavkit

import (
	"context"
	"fmt"
	"strings"
)

// Calendar is a calendar collection found by Discover.
type Calendar struct {
	// Path is the collection path as the server reported it, e.g.
	// "/123456789/calendars/work/". Pass it to ListObjects unchanged.
	Path string
	// Name is the display name, falling back to Path when the server sends
	// none. Servers allow calendars without a name.
	Name string
}

// Discover walks the CalDAV discovery chain and returns the calendar home and
// the calendars inside it.
//
// The chain is current-user-principal -> calendar-home-set -> the calendars.
// Servers differ in what they answer on the endpoint itself: some report the
// home set right away, so it is asked for together with the principal and one
// round trip is skipped when the answer is there.
//
// Every hop goes through Client.do, so a shard redirect on any of them is
// replayed with credentials and remembered in Origin.
func (c *Client) Discover(ctx context.Context) (string, []Calendar, error) {
	root, err := c.propfind(ctx, c.cfg.Endpoint, depthResource, "d:current-user-principal", "c:calendar-home-set")
	if err != nil {
		return "", nil, fmt.Errorf("caldavkit: discover: %w", err)
	}
	props := mergedProps(root)

	home := hrefOf(props.CalendarHomeSet)
	if home == "" {
		principal := hrefOf(props.CurrentUserPrincipal)
		if principal == "" {
			return "", nil, fmt.Errorf("caldavkit: discover: server reported neither a calendar home nor a current user principal")
		}
		if home, err = c.calendarHome(ctx, principal); err != nil {
			return "", nil, fmt.Errorf("caldavkit: discover: %w", err)
		}
	}
	home = withTrailingSlash(home)

	calendars, err := c.calendarsIn(ctx, home)
	if err != nil {
		return "", nil, fmt.Errorf("caldavkit: discover: %w", err)
	}
	return home, calendars, nil
}

// calendarHome asks one principal for its calendar home set.
func (c *Client) calendarHome(ctx context.Context, principal string) (string, error) {
	ms, err := c.propfind(ctx, principal, depthResource, "c:calendar-home-set")
	if err != nil {
		return "", err
	}
	home := hrefOf(mergedProps(ms).CalendarHomeSet)
	if home == "" {
		return "", fmt.Errorf("principal %s reports no calendar home", pathOf(principal))
	}
	return home, nil
}

// calendarsIn lists the calendar collections directly inside home. The home
// collection itself and non-calendar collections (address books, plain
// folders) are skipped.
func (c *Client) calendarsIn(ctx context.Context, home string) ([]Calendar, error) {
	ms, err := c.propfind(ctx, home, depthChildren, "d:resourcetype", "d:displayname")
	if err != nil {
		return nil, err
	}
	calendars := make([]Calendar, 0, len(ms.Responses))
	for _, response := range ms.Responses {
		if response.Href == "" || samePath(response.Href, home) {
			continue
		}
		props := propsOf(response)
		if props.ResourceType == nil || props.ResourceType.Calendar == nil {
			continue
		}
		name := props.DisplayName
		if name == "" {
			name = response.Href
		}
		calendars = append(calendars, Calendar{Path: response.Href, Name: name})
	}
	return calendars, nil
}

// mergedProps merges the successful properties of every response. A Depth: 0
// PROPFIND answers with one response; merging keeps the code honest if a server
// splits the answer.
func mergedProps(ms *davMultistatus) davProp {
	var merged davProp
	for _, response := range ms.Responses {
		mergeProps(&merged, propsOf(response))
	}
	return merged
}

func hrefOf(href *davHref) string {
	if href == nil {
		return ""
	}
	return strings.TrimSpace(href.Href)
}

// withTrailingSlash normalizes a collection href for a Depth: 1 listing.
func withTrailingSlash(href string) string {
	if strings.HasSuffix(href, "/") {
		return href
	}
	return href + "/"
}
