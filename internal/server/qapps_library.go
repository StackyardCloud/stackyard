package server

import (
	"time"

	"github.com/google/uuid"
)

// The Q Apps library: one item per published app version, with categories
// (at most ten per instance, three per item), ratings and verification.
// Publishing an app makes it PUBLISHED; a DISABLED or deleted item returns
// it to DRAFT.

type qappItem struct {
	id, appID, status string
	appVersion        int
	categories        []string
	created, updated  time.Time
	rated, verified   bool
}

type qappCategory struct {
	id, title, color string
}

func (inst *qappInstance) categoryOut(id string) map[string]any {
	c := inst.categories[id]
	n := 0
	for _, it := range inst.items {
		if containsString(it.categories, id) {
			n++
		}
	}
	out := map[string]any{"id": c.id, "title": c.title, "appCount": float64(n)}
	if c.color != "" {
		out["color"] = c.color
	}
	return out
}

func (inst *qappInstance) itemOut(it *qappItem) map[string]any {
	cats := []any{}
	for _, id := range it.categories {
		if inst.categories[id] != nil {
			cats = append(cats, inst.categoryOut(id))
		}
	}
	users := 0.0
	if inst.installed[it.appID] {
		users = 1
	}
	rating := 0.0
	if it.rated {
		rating = 1
	}
	return map[string]any{
		"libraryItemId": it.id, "appId": it.appID, "appVersion": float64(it.appVersion), "categories": cats,
		"status": it.status, "createdAt": qappISO(it.created), "createdBy": qappUser, "updatedAt": qappISO(it.updated),
		"updatedBy": qappUser, "ratingCount": rating, "isRatedByUser": it.rated, "userCount": users, "isVerified": it.verified,
	}
}

func (inst *qappInstance) item(id string) (*qappItem, *wsdmErr) {
	if it := inst.items[id]; it != nil {
		return it, nil
	}
	return nil, qappNotFound("Library item", id)
}

func (inst *qappInstance) checkCategories(ids []string) *wsdmErr {
	for _, id := range ids {
		if inst.categories[id] == nil {
			return qappNotFound("Category", id)
		}
	}
	return nil
}

func (s *Server) qappCreateItem(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		a, e := inst.app(lcoreStr(req.in, "appId"))
		if e != nil {
			return nil, e
		}
		n, _ := lcoreInt(req.in, "appVersion")
		if a.version(n) == nil {
			return nil, qappNotFound("Q App version", a.id)
		}
		if inst.itemFor(a.id) != nil {
			return nil, wsdmInvalid("Q App %s is already in the library", a.id)
		}
		cats := lcoreStrings(lcoreList(req.in, "categories"))
		if e := inst.checkCategories(cats); e != nil {
			return nil, e
		}
		if len(inst.items) >= qappMaxItems {
			return nil, qappQuota("Library item", "at most %d library items per instance", qappMaxItems)
		}
		now := time.Now().UTC()
		it := &qappItem{id: uuid.NewString(), appID: a.id, status: "PUBLISHED", appVersion: n, categories: cats, created: now, updated: now}
		inst.items[it.id] = it
		out := inst.itemOut(it)
		delete(out, "appId")
		delete(out, "appVersion")
		delete(out, "categories")
		return out, nil
	})
}

func (s *Server) qappGetItem(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		it, e := inst.item(lcoreStr(req.in, "libraryItemId"))
		if e != nil {
			return nil, e
		}
		if app := lcoreStr(req.in, "appId"); app != "" && app != it.appID {
			return nil, qappNotFound("Library item", it.id)
		}
		return inst.itemOut(it), nil
	})
}

func (s *Server) qappUpdateItem(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		it, e := inst.item(lcoreStr(req.in, "libraryItemId"))
		if e != nil {
			return nil, e
		}
		next := *it
		if v := lcoreStr(req.in, "status"); v != "" {
			next.status = v
		}
		if _, ok := req.in["categories"]; ok {
			next.categories = lcoreStrings(lcoreList(req.in, "categories"))
			if e := inst.checkCategories(next.categories); e != nil {
				return nil, e
			}
		}
		next.updated = time.Now().UTC()
		inst.items[it.id] = &next
		return inst.itemOut(&next), nil
	})
}

func (s *Server) qappUpdateItemMetadata(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		it, e := inst.item(lcoreStr(req.in, "libraryItemId"))
		if e != nil {
			return nil, e
		}
		next := *it
		if v, ok := req.in["isVerified"].(bool); ok {
			next.verified = v
		}
		inst.items[it.id] = &next
		return map[string]any{}, nil
	})
}

func (s *Server) qappDeleteItem(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		it, e := inst.item(lcoreStr(req.in, "libraryItemId"))
		if e != nil {
			return nil, e
		}
		delete(inst.items, it.id)
		return map[string]any{}, nil
	})
}

func (s *Server) qappListItems(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		cat := lcoreStr(req.in, "categoryId")
		if cat != "" && inst.categories[cat] == nil {
			return nil, qappNotFound("Category", cat)
		}
		var ids []string
		for _, id := range wsdmSortedIDs(inst.items, func(it *qappItem) string { return qappISO(it.created) }) {
			if cat == "" || containsString(inst.items[id].categories, cat) {
				ids = append(ids, id)
			}
		}
		limit, _ := lcoreInt(req.in, "limit")
		start, end, next, ok := lcorePage(lcoreStr(req.in, "nextToken"), len(ids), limit, 100)
		if !ok {
			return nil, wsdmInvalid("invalid nextToken")
		}
		items := []any{}
		for _, id := range ids[start:end] {
			items = append(items, inst.itemOut(inst.items[id]))
		}
		return map[string]any{"libraryItems": items, "nextToken": next}, nil
	})
}

func (s *Server) qappRate(req wsdmReq, rate bool) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		it, e := inst.item(lcoreStr(req.in, "libraryItemId"))
		if e != nil {
			return nil, e
		}
		if it.rated == rate {
			if rate {
				return nil, qappConflict("Library item", it.id, "you have already rated library item %s", it.id)
			}
			return nil, qappConflict("Library item", it.id, "you have not rated library item %s", it.id)
		}
		next := *it
		next.rated = rate
		inst.items[it.id] = &next
		return map[string]any{}, nil
	})
}

func (s *Server) qappRateItem(req wsdmReq) (map[string]any, *wsdmErr) { return s.qappRate(req, true) }

func (s *Server) qappUnrateItem(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappRate(req, false)
}

// ---- categories ----

func (s *Server) qappCreateCategories(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		next := map[string]*qappCategory{}
		for id, c := range inst.categories {
			next[id] = c
		}
		for _, raw := range lcoreList(req.in, "categories") {
			m, _ := raw.(map[string]any)
			c := &qappCategory{id: lcoreStr(m, "id"), title: lcoreStr(m, "title"), color: lcoreStr(m, "color")}
			if c.id == "" {
				c.id = uuid.NewString()
			}
			if next[c.id] != nil {
				return nil, qappConflict("Category", c.id, "category %s already exists", c.id)
			}
			for _, other := range next {
				if other.title == c.title {
					return nil, qappConflict("Category", other.id, "a category titled %s already exists", c.title)
				}
			}
			next[c.id] = c
		}
		if len(next) > qappMaxCategories {
			return nil, wsdmInvalid("an instance has at most %d categories", qappMaxCategories)
		}
		inst.categories = next
		return map[string]any{}, nil
	})
}

func (s *Server) qappUpdateCategories(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		next := map[string]*qappCategory{}
		for id, c := range inst.categories {
			next[id] = c
		}
		for _, raw := range lcoreList(req.in, "categories") {
			m, _ := raw.(map[string]any)
			c := &qappCategory{id: lcoreStr(m, "id"), title: lcoreStr(m, "title"), color: lcoreStr(m, "color")}
			if next[c.id] == nil {
				return nil, qappNotFound("Category", c.id)
			}
			for _, other := range next {
				if other.title == c.title && other.id != c.id {
					return nil, qappConflict("Category", other.id, "a category titled %s already exists", c.title)
				}
			}
			next[c.id] = c
		}
		inst.categories = next
		return map[string]any{}, nil
	})
}

func (s *Server) qappDeleteCategories(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		ids := lcoreStrings(lcoreList(req.in, "categories"))
		if e := inst.checkCategories(ids); e != nil {
			return nil, e
		}
		for _, it := range inst.items {
			for _, id := range ids {
				if containsString(it.categories, id) {
					return nil, qappConflict("Category", id, "category %s is used by library item %s", id, it.id)
				}
			}
		}
		next := map[string]*qappCategory{}
		for id, c := range inst.categories {
			if !containsString(ids, id) {
				next[id] = c
			}
		}
		inst.categories = next
		return map[string]any{}, nil
	})
}

func (s *Server) qappListCategories(req wsdmReq) (map[string]any, *wsdmErr) {
	return s.qappDo(req, func(st *qappStore, inst *qappInstance) (map[string]any, *wsdmErr) {
		out := []any{}
		for _, id := range wsdmSortedIDs(inst.categories, func(c *qappCategory) string { return c.title }) {
			out = append(out, inst.categoryOut(id))
		}
		return map[string]any{"categories": out}, nil
	})
}
