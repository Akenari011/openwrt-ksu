// Charge policy shim for Android containers (U30 Air Unisoc-only feature; reads via fs.stdin.read).
import * as fs from 'fs';

let action = ARGV[0] || 'get';
if (action == 'get') {
    print('{"ok":true,"supported":false,"available":false,"capacity":null,"current_ma":null,"status":"","online":false,"enabled":false,"start":70,"stop":80,"power_on":false,"full_once":false,"paused":false,"stopped":false,"reason":"","pending":false}\n');
} else {
    if (action == 'configure') fs.stdin.read(4096);
    print('{"ok":false,"error":"charge_unavailable"}\n');
    exit(1);
}
