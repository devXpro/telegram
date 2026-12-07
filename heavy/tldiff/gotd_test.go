package tldiff

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"

	"github.com/devXpro/telegram/pkg/tl"
)

// registry is gotd's constructor registry: an empty object for every type and request id of tg.
var registry = tg.TypesConstructorMap()

// gotdNames maps the ids of tg to gotd's names ("message", "help.getConfig").
var gotdNames = func() map[uint32]string {
	names := map[uint32]string{}
	for id, s := range tg.TypesMap() {
		name, _, _ := strings.Cut(s, "#")
		names[id] = name
	}
	return names
}()

// shared reports whether gotd's tg declares the id of c too.
func shared(c *tl.Combinator) bool {
	_, ok := registry[c.ID]
	return ok
}

// gotdObject returns an empty gotd object for the id of o. A generic request (one with a !X param) gets its query
// prepared the same way, from the nested call in o: gotd decodes a query into the object it is given, as it cannot
// pick one from the id.
func gotdObject(s *tl.Schema, o *tl.Object) (bin.Object, error) {
	mk, ok := registry[o.ID]
	if !ok {
		return nil, fmt.Errorf("gotd has no %s#%08x", o.Name, o.ID)
	}
	obj := mk()
	fn := s.FunctionByID(o.ID)
	if fn == nil {
		return obj, nil
	}
	for _, p := range fn.Params {
		if p.Type.Kind() != tl.KindCall {
			continue
		}
		inner, ok := o.Obj(p.Name)
		if !ok {
			return nil, fmt.Errorf("%s: no call in %s", o.Name, p.Name)
		}
		query, err := gotdObject(s, inner)
		if err != nil {
			return nil, err
		}
		if err := setQuery(obj, query); err != nil {
			return nil, err
		}
	}
	return obj, nil
}

var objectType = reflect.TypeFor[bin.Object]()

// setQuery sets the bin.Object field of a generic gotd request (its Query).
func setQuery(obj, query bin.Object) error {
	v := reflect.ValueOf(obj).Elem()
	for i := range v.NumField() {
		if v.Type().Field(i).Type == objectType {
			v.Field(i).Set(reflect.ValueOf(query))
			return nil
		}
	}
	return fmt.Errorf("%T has no bin.Object field", obj)
}

// viaGotd decodes data, our encoding of o, with gotd and re-encodes it with gotd. gotd must take all of data.
func viaGotd(s *tl.Schema, o *tl.Object, data []byte) ([]byte, error) {
	obj, err := gotdObject(s, o)
	if err != nil {
		return nil, err
	}
	b := &bin.Buffer{Buf: append([]byte(nil), data...)}
	if err := obj.Decode(b); err != nil {
		return nil, fmt.Errorf("gotd does not decode it: %w", err)
	}
	if b.Len() != 0 {
		return nil, fmt.Errorf("gotd leaves %d of %d bytes", b.Len(), len(data))
	}
	var out bin.Buffer
	if err := obj.Encode(&out); err != nil {
		return nil, fmt.Errorf("gotd does not encode it back: %w", err)
	}
	return out.Buf, nil
}
