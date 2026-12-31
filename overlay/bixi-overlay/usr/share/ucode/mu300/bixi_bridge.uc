// SPDX-License-Identifier: MIT
// Shared synchronous Unix-domain JSON-RPC client for /run/bixi-owrt/bridge.sock.
// Uses kernel poll(2) via ucode socket.poll() + CLOCK_MONOTONIC instead of uloop
// to avoid uloop.handle callback delete() UAF (SIGSEGV) and guarantee strict timeouts.
'use strict';

import * as socket from 'socket';

export const DEFAULT_BRIDGE_SOCK = '/run/bixi-owrt/bridge.sock';

function mono_ms() {
	let c = clock(true);
	if (type(c) == 'array' && length(c) >= 2)
		return c[0] * 1000 + int(c[1] / 1000000);
	return time() * 1000;
}

export function call_raw(req_obj, timeout_ms, max_bytes, sock_path) {
	let ms = int(timeout_ms || 25000);
	if (!ms || ms < 500) ms = 25000;
	let limit = int(max_bytes || 524288);
	if (!limit || limit < 4096) limit = 524288;
	let path = sock_path || getenv('BIXI_OWRT_BRIDGE_SOCK') || DEFAULT_BRIDGE_SOCK;

	let peer = socket.connect({ path }, null, null, min(ms, 2000));
	if (!peer)
		return { ok: false, error: 'bridge socket unavailable', raw: '' };

	let wire = sprintf('%J\n', req_obj);
	if (peer.send(wire, socket.MSG_NOSIGNAL) != length(wire)) {
		peer.close();
		return { ok: false, error: 'bridge send failed', raw: '' };
	}

	let deadline = mono_ms() + ms;
	let buf = '';
	let timed_out = false;

	while (true) {
		let rem = deadline - mono_ms();
		if (rem <= 0) {
			timed_out = true;
			break;
		}
		// IMPORTANT (OpenWrt ucode socket.poll): on timeout it returns [[peer, 0]]
		// (length 1 with revents == 0). Always check revents bitmask, never array length alone!
		let ready = socket.poll(rem, [peer, socket.POLLIN]);
		if (!ready || !length(ready)) {
			break;
		}
		let revents = ready[0]?.[1] ?? 0;
		if (revents === 0) {
			timed_out = true;
			break;
		}
		if (revents & (socket.POLLIN | socket.POLLHUP | socket.POLLERR)) {
			let chunk = peer.recv(16384, socket.MSG_DONTWAIT);
			if (chunk == null || !length(chunk)) {
				break;
			}
			buf += chunk;
			if (length(buf) >= limit) {
				break;
			}
			let nl = index(buf, '\n');
			if (nl >= 0) {
				buf = substr(buf, 0, nl);
				break;
			}
		} else {
			break;
		}
	}
	peer.close();

	if (timed_out)
		return { ok: false, error: 'bridge request timed out', raw: '' };

	buf = trim(buf);
	if (!length(buf))
		return { ok: false, error: 'empty bridge response', raw: '' };

	return { ok: true, error: null, raw: buf };
};

export function call_json(req_obj, timeout_ms, max_bytes, sock_path) {
	let r = call_raw(req_obj, timeout_ms, max_bytes, sock_path);
	if (!r.ok)
		return { ok: false, error: r.error };
	try {
		return json(r.raw);
	} catch (e) {
		return { ok: false, error: 'invalid bridge JSON' };
	}
};
