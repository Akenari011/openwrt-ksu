// CPU0 deep idle shim for Android containers (Unisoc UMS9620-only feature; reads via fs.stdin.read).
import * as fs from 'fs';

let action = ARGV[0] || 'get';
if (action == 'get') {
    print('{"ok":true,"supported":false,"enabled":false,"mixed":false,"states":[]}\n');
} else if (action == 'boot') {
    print('{"ok":true,"skipped":true}\n');
} else if (action == 'apply') {
    fs.stdin.read(4096);
    print('{"ok":false,"error":"此平台不提供 CPU0 深度休眠开关"}\n');
    exit(1);
} else {
    print('{"ok":false,"error":"CPU0 深度休眠操作无效"}\n');
    exit(1);
}
