package tglite

import (
	"encoding/binary"

	"github.com/gotd/td/bin"

	"github.com/devXpro/telegram/pkg/tl/tdlib"
)

// Every request goes out wrapped, the way TDLib writes its connection header (td/telegram/net/MtprotoHeader.cpp):
// the bytes of the generic calls before their query, then the query's own bytes.
//
//	the first request of a connection:  invokeWithLayer(layer, initConnection(api_id, device…, invokeWithoutUpdates(query)))
//	every other request:                invokeWithoutUpdates(query)
//
// invokeWithoutUpdates keeps Telegram from subscribing the connection to updates, which the client does not read. It
// sits closest to the method, so the first request differs from the others only by the initConnection head.
// Telethon (receive_updates=False) puts it around initConnection instead and wraps every later request the same way;
// gotd wraps every level. All are generic calls (!X) and Telegram reads them in any order.

// The ids of the generic calls, as TDLib's schema declares them (checked against it by the tests).
const (
	idInvokeWithLayer      = 0xda9b0d0d
	idInitConnection       = 0xc1cd5ea9
	idInvokeWithoutUpdates = 0xbf9459b7
)

// noUpdatesPrefix is the head of invokeWithoutUpdates: its id.
var noUpdatesPrefix = binary.LittleEndian.AppendUint32(nil, idInvokeWithoutUpdates)

// initPrefix is the head of invokeWithLayer(tdlib.Layer, initConnection(…, invokeWithoutUpdates(…))): everything
// before the query.
func initPrefix(appID int, d Device) []byte {
	var b bin.Buffer
	b.PutID(idInvokeWithLayer)
	b.PutInt(tdlib.Layer)
	b.PutID(idInitConnection)
	b.PutInt(0) // flags: no proxy, no params
	b.PutInt(appID)
	b.PutString(d.Model)      // device_model
	b.PutString(d.System)     // system_version
	b.PutString(d.AppVersion) // app_version
	b.PutString(d.LangCode)   // system_lang_code
	b.PutString("")           // lang_pack: empty for an app without its own language pack
	b.PutString(d.LangCode)   // lang_code
	b.PutID(idInvokeWithoutUpdates)
	return b.Buf
}

// prefixed is a query behind the heads of the calls that wrap it.
type prefixed struct {
	prefix []byte
	query  bin.Encoder
}

// Encode implements bin.Encoder.
func (p prefixed) Encode(b *bin.Buffer) error {
	b.Put(p.prefix)
	return p.query.Encode(b)
}

// TypeID is the id of the outermost call, for mtproto's logs.
func (p prefixed) TypeID() uint32 { return binary.LittleEndian.Uint32(p.prefix) }

// inits reports whether p carries initConnection.
func (p prefixed) inits() bool { return p.TypeID() == idInvokeWithLayer }
