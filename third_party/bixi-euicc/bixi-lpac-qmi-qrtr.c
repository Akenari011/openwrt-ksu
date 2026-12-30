// SPDX-License-Identifier: GPL-3.0-or-later
/*
 * bixi-lpac-qmi-qrtr.c - Zero-dependency Linux AF_QIPCRTR QMI UIM APDU backend for lpac 2.3.0
 *
 * Adapted for Xiaomi bixi (SM8750): discovers UIM on the same QRTR node as the NAS
 * service (using dedicated short-lived lookup sockets and a clean QMI data socket;
 * never assumes a fixed modem node) and supports ISO7816 logical channels 1..19.
 * Speaks QMI_SERVICE_UIM (0x0B) directly without libqmi-glib / libqrtr-glib / glib2:
 *   - QMI_UIM_SEND_APDU            (0x003B)
 *   - QMI_UIM_LOGICAL_CHANNEL      (0x003F) [Close Logical Channel: TLV 0x01 Slot, TLV 0x11 Channel ID]
 *   - QMI_UIM_OPEN_LOGICAL_CHANNEL (0x0042) [Open Logical Channel:  TLV 0x01 Slot, TLV 0x10 AID]
 */

#define _DEFAULT_SOURCE

#include "driver/apdu/qmi_qrtr.h"

#include <euicc/interface.h>
#include <lpac/utils.h>

#include <endian.h>
#include <errno.h>
#include <poll.h>
#include <stdbool.h>
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <sys/time.h>
#include <time.h>
#include <unistd.h>

#if defined(__has_include) && __has_include(<linux/qrtr.h>)
#include <linux/qrtr.h>
#else
struct sockaddr_qrtr {
    sa_family_t sq_family;
    uint32_t    sq_node;
    uint32_t    sq_port;
};

#define QRTR_PORT_CTRL       0xfffffffeu
#define QRTR_TYPE_NEW_SERVER 4u
#define QRTR_TYPE_NEW_LOOKUP 10u

struct qrtr_ctrl_pkt {
    uint32_t cmd;
    union {
        struct {
            uint32_t service;
            uint32_t instance;
            uint32_t node;
            uint32_t port;
        } server;
        struct {
            uint32_t node;
            uint32_t port;
        } client;
    };
} __attribute__((packed));
#endif

#ifndef AF_QIPCRTR
#define AF_QIPCRTR 42
#endif

#define QMI_SERVICE_UIM              11u
#define QMI_SERVICE_NAS              3u
#define MAX_NAS_NODES                64u
#define MAX_UIM_ENTRIES              64u
#define QMI_UIM_SEND_APDU            0x003Bu
#define QMI_UIM_LOGICAL_CHANNEL      0x003Fu
#define QMI_UIM_OPEN_LOGICAL_CHANNEL 0x0042u

#define QMI_ERR_DEVICE_NOT_READY     0x0034u
#define QMI_ERR_SIM_FILE_NOT_FOUND   0x0050u

#define ENV_UIM_SLOT "LPAC_APDU_QMI_UIM_SLOT"

struct u60_qrtr_uim {
    int                  fd;
    struct sockaddr_qrtr addr;
    uint16_t             txn;
    uint8_t              slot;
    int                  last_channel;
};

struct qrtr_svc_entry {
    uint32_t node;
    uint32_t port;
    uint32_t instance;
};

static int64_t mono_ms(void)
{
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (int64_t)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
}

static uint16_t get_le16(const uint8_t *p)
{
    return (uint16_t)p[0] | ((uint16_t)p[1] << 8);
}

static void put_le16(uint8_t *p, uint16_t v)
{
    p[0] = (uint8_t)(v & 0xffu);
    p[1] = (uint8_t)(v >> 8);
}

static ssize_t qrtr_recv_until(int fd, uint8_t *buf, size_t cap, struct sockaddr_qrtr *from, int64_t deadline)
{
    for (;;) {
        int64_t left = deadline - mono_ms();
        if (left <= 0) {
            errno = ETIMEDOUT;
            return -1;
        }
        struct pollfd pfd = { .fd = fd, .events = POLLIN };
        int rc = poll(&pfd, 1, (int)(left > 2000 ? 2000 : left));
        if (rc == 0)
            continue;
        if (rc < 0) {
            if (errno == EINTR)
                continue;
            return -1;
        }
        socklen_t flen = sizeof(*from);
        ssize_t n = recvfrom(fd, buf, cap, 0, (struct sockaddr *)from, &flen);
        if (n < 0) {
            if (errno == EINTR || errno == EAGAIN || errno == EWOULDBLOCK)
                continue;
            return -1;
        }
        return n;
    }
}

static int qrtr_lookup_service(uint32_t service, struct qrtr_svc_entry *out,
                               size_t max_out, size_t *out_count, int timeout_ms)
{
    *out_count = 0;

    int lfd = socket(AF_QIPCRTR, SOCK_DGRAM | SOCK_CLOEXEC, 0);
    if (lfd < 0) {
        fprintf(stderr, "qmi_qrtr: [ERR:QRTR_UNAVAILABLE] socket(AF_QIPCRTR) failed: %s\n", strerror(errno));
        return -1;
    }

    struct timeval tv = { .tv_sec = 1, .tv_usec = 0 };
    (void)setsockopt(lfd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));

    struct sockaddr_qrtr local_sq;
    memset(&local_sq, 0, sizeof(local_sq));
    socklen_t slen = sizeof(local_sq);
    if (getsockname(lfd, (struct sockaddr *)&local_sq, &slen) < 0) {
        fprintf(stderr, "qmi_qrtr: [ERR:QRTR_UNAVAILABLE] getsockname failed: %s\n", strerror(errno));
        close(lfd);
        return -1;
    }

    struct sockaddr_qrtr ctrl;
    memset(&ctrl, 0, sizeof(ctrl));
    ctrl.sq_family = AF_QIPCRTR;
    ctrl.sq_node = local_sq.sq_node;
    ctrl.sq_port = QRTR_PORT_CTRL;

    struct qrtr_ctrl_pkt lookup;
    memset(&lookup, 0, sizeof(lookup));
    lookup.cmd = htole32(QRTR_TYPE_NEW_LOOKUP);
    lookup.server.service = htole32(service);
    lookup.server.instance = 0;

    if (sendto(lfd, &lookup, sizeof(lookup), 0, (struct sockaddr *)&ctrl, sizeof(ctrl)) < 0) {
        fprintf(stderr, "qmi_qrtr: [ERR:QRTR_UNAVAILABLE] sendto(NEW_LOOKUP svc=%u) failed: %s\n",
                service, strerror(errno));
        close(lfd);
        return -1;
    }

    int64_t deadline = mono_ms() + timeout_ms;
    for (;;) {
        struct qrtr_ctrl_pkt msg;
        struct sockaddr_qrtr from;
        memset(&from, 0, sizeof(from));
        ssize_t n = qrtr_recv_until(lfd, (uint8_t *)&msg, sizeof(msg), &from, deadline);
        if (n < 0)
            break;
        if (n != (ssize_t)sizeof(msg) || from.sq_port != QRTR_PORT_CTRL)
            continue;
        uint32_t cmd = le32toh(msg.cmd);
        if (cmd != QRTR_TYPE_NEW_SERVER)
            continue;

        uint32_t svc = le32toh(msg.server.service);
        uint32_t inst = le32toh(msg.server.instance);
        uint32_t node = le32toh(msg.server.node);
        uint32_t port = le32toh(msg.server.port);

        if (svc == 0 && inst == 0 && node == 0 && port == 0)
            break; /* End-of-lookup sentinel */

        if (svc == service && port != 0) {
            bool seen = false;
            for (size_t i = 0; i < *out_count; i++) {
                if (out[i].node == node && out[i].port == port) {
                    seen = true;
                    break;
                }
            }
            if (!seen && *out_count < max_out) {
                out[*out_count].node = node;
                out[*out_count].port = port;
                out[*out_count].instance = inst;
                (*out_count)++;
            }
        }
    }

    close(lfd);
    return 0;
}

static bool find_card_result_tlv(const uint8_t *rx, size_t end, uint8_t *out_sw1, uint8_t *out_sw2)
{
    size_t pos = 7;
    while (pos + 3 <= end) {
        uint8_t  t = rx[pos];
        uint16_t l = get_le16(rx + pos + 1);
        pos += 3;
        if (pos + l > end)
            break;
        if (t == 0x11 && l >= 2) {
            *out_sw1 = rx[pos];
            *out_sw2 = rx[pos + 1];
            return true;
        }
        pos += l;
    }
    return false;
}

static bool is_aid_not_found_sw(uint8_t sw1, uint8_t sw2)
{
    uint16_t sw = (uint16_t)(((uint16_t)sw1 << 8) | sw2);
    return sw == 0x6A82u || sw == 0x6A88u || sw == 0x6999u;
}

/* Send synchronous QMI request over QRTR and return response TLV payload offset (7) + total length.
 * Returns >= 7 on QMI_RESULT_SUCCESS, -2 on QMI_RESULT_FAILURE (still writing *out_end and
 * *out_qmi_err so callers can inspect TLV 0x11 Card Result), or -1 on transport/framing error. */
static ssize_t qmi_uim_call(struct u60_qrtr_uim *q, uint16_t msg_id,
                            const uint8_t *tlvs, size_t tlv_len,
                            uint8_t *rx_buf, size_t rx_cap,
                            int timeout_ms, uint16_t *out_qmi_err,
                            size_t *out_end)
{
    if (out_qmi_err) *out_qmi_err = 0xffffu;
    if (out_end) *out_end = 0;
    if (!q || q->fd < 0 || tlv_len > 2048)
        return -1;

    uint16_t txn = ++q->txn;
    if (txn == 0)
        txn = ++q->txn;

    uint8_t req[2064];
    req[0] = 0x00; /* QMI request flag */
    put_le16(req + 1, txn);
    put_le16(req + 3, msg_id);
    put_le16(req + 5, (uint16_t)tlv_len);
    if (tlv_len > 0)
        memcpy(req + 7, tlvs, tlv_len);

    if (sendto(q->fd, req, 7 + tlv_len, 0, (struct sockaddr *)&q->addr, sizeof(q->addr)) < 0) {
        fprintf(stderr, "qmi_qrtr: [ERR:APDU_IO] sendto(msg=0x%04x) failed: %s\n",
                msg_id, strerror(errno));
        return -1;
    }

    int64_t deadline = mono_ms() + timeout_ms;
    for (;;) {
        struct sockaddr_qrtr from;
        memset(&from, 0, sizeof(from));
        ssize_t n = qrtr_recv_until(q->fd, rx_buf, rx_cap, &from, deadline);
        if (n < 0) {
            fprintf(stderr, "qmi_qrtr: [ERR:APDU_IO] recv(msg=0x%04x) failed: %s\n",
                    msg_id, strerror(errno));
            return -1;
        }
        if (from.sq_node != q->addr.sq_node || from.sq_port != q->addr.sq_port || n < 7)
            continue;
        if (rx_buf[0] != 0x02) /* Only match QMI response (ignore unsolicited indications) */
            continue;
        if (get_le16(rx_buf + 1) != txn || get_le16(rx_buf + 3) != msg_id)
            continue;

        uint16_t plen = get_le16(rx_buf + 5);
        if ((size_t)n < 7u + (size_t)plen) {
            fprintf(stderr, "qmi_qrtr: [ERR:APDU_IO] truncated QMI response (msg=0x%04x)\n", msg_id);
            return -1;
        }

        /* Parse Operation Result TLV 0x02 (mandatory on all QMI responses) */
        size_t pos = 7, end = 7u + (size_t)plen;
        if (out_end) *out_end = end;
        bool saw_result = false;
        uint16_t res_code = 0;
        uint16_t err_code = 0;
        while (pos + 3 <= end) {
            uint8_t  t = rx_buf[pos];
            uint16_t l = get_le16(rx_buf + pos + 1);
            pos += 3;
            if (pos + l > end)
                break;
            if (t == 0x02 && l >= 4) {
                saw_result = true;
                res_code = get_le16(rx_buf + pos);
                err_code = get_le16(rx_buf + pos + 2);
                break;
            }
            pos += l;
        }
        if (!saw_result) {
            fprintf(stderr, "qmi_qrtr: [ERR:APDU_IO] missing Result TLV 0x02 (msg=0x%04x)\n", msg_id);
            return -1;
        }
        if (out_qmi_err) *out_qmi_err = (res_code == 0) ? 0u : err_code;
        if (res_code != 0)
            return -2;
        return (ssize_t)end;
    }
}

static void raw_close_channel(struct u60_qrtr_uim *q, uint8_t channel)
{
    if (!q || q->fd < 0 || channel == 0)
        return;

    /* QMI_UIM_LOGICAL_CHANNEL (0x003F):
     * TLV 0x01: Slot (uint8)
     * TLV 0x11: Channel ID (uint8) */
    uint8_t tlvs[8] = {
        0x01, 0x01, 0x00, q->slot,
        0x11, 0x01, 0x00, channel
    };
    uint8_t rx[512];
    uint16_t qerr = 0;
    ssize_t rc = qmi_uim_call(q, QMI_UIM_LOGICAL_CHANNEL, tlvs, sizeof(tlvs), rx, sizeof(rx), 6000, &qerr, NULL);
    if (rc < 0) {
        fprintf(stderr, "qmi_qrtr: close_logical_channel(ch=%u) warning (rc=%zd, qmi_err=0x%04x)\n",
                channel, rc, qerr);
    }
    if (q->last_channel == (int)channel)
        q->last_channel = -1;
}

static int apdu_interface_connect(struct euicc_ctx *ctx)
{
    struct u60_qrtr_uim *q = ctx ? ctx->apdu.interface->userdata : NULL;
    if (!q)
        return -1;
    if (q->fd >= 0) {
        close(q->fd);
        q->fd = -1;
    }

    /* Phase 1: discover NAS (QMI service 3) QRTR node(s) on a dedicated lookup socket. */
    struct qrtr_svc_entry nas_entries[MAX_NAS_NODES];
    size_t nas_count = 0;
    if (qrtr_lookup_service(QMI_SERVICE_NAS, nas_entries, MAX_NAS_NODES, &nas_count, 1500) < 0)
        return -1;

    /* Phase 2: discover UIM (QMI service 11) on a second independent lookup socket. */
    struct qrtr_svc_entry uim_entries[MAX_UIM_ENTRIES];
    size_t uim_count = 0;
    if (qrtr_lookup_service(QMI_SERVICE_UIM, uim_entries, MAX_UIM_ENTRIES, &uim_count, 2000) < 0)
        return -1;

    bool found = false;
    uint32_t best_inst = 0xffffffffu;
    struct sockaddr_qrtr best_addr;
    memset(&best_addr, 0, sizeof(best_addr));

    for (size_t i = 0; i < uim_count; i++) {
        bool matches_nas = false;
        for (size_t j = 0; j < nas_count; j++) {
            if (nas_entries[j].node == uim_entries[i].node) {
                matches_nas = true;
                break;
            }
        }
        if (matches_nas && (!found || uim_entries[i].instance < best_inst)) {
            best_addr.sq_family = AF_QIPCRTR;
            best_addr.sq_node = uim_entries[i].node;
            best_addr.sq_port = uim_entries[i].port;
            best_inst = uim_entries[i].instance;
            found = true;
        }
    }

    if (!found && uim_count > 0) {
        best_addr.sq_family = AF_QIPCRTR;
        best_addr.sq_node = uim_entries[0].node;
        best_addr.sq_port = uim_entries[0].port;
        found = true;
    }

    if (!found) {
        fprintf(stderr, "qmi_qrtr: [ERR:QRTR_UNAVAILABLE] UIM service not found on NAS QRTR node(s)\n");
        return -1;
    }

    /* Phase 3: open a third clean AF_QIPCRTR socket dedicated exclusively to QMI data traffic
     * (never sent NEW_LOOKUP, so control-plane service broadcasts will never pollute it). */
    int fd = socket(AF_QIPCRTR, SOCK_DGRAM | SOCK_CLOEXEC, 0);
    if (fd < 0) {
        fprintf(stderr, "qmi_qrtr: [ERR:QRTR_UNAVAILABLE] socket(AF_QIPCRTR) data failed: %s\n", strerror(errno));
        return -1;
    }
    struct timeval tv = { .tv_sec = 2, .tv_usec = 0 };
    (void)setsockopt(fd, SOL_SOCKET, SO_RCVTIMEO, &tv, sizeof(tv));

    q->fd = fd;
    q->addr = best_addr;
    q->last_channel = -1;
    return 0;
}

static void apdu_interface_disconnect(struct euicc_ctx *ctx)
{
    struct u60_qrtr_uim *q = ctx ? ctx->apdu.interface->userdata : NULL;
    if (!q)
        return;
    if (q->last_channel > 0)
        raw_close_channel(q, (uint8_t)q->last_channel);
    if (q->fd >= 0) {
        close(q->fd);
        q->fd = -1;
    }
}

static int apdu_interface_logic_channel_open(struct euicc_ctx *ctx, const uint8_t *aid, uint8_t aid_len)
{
    struct u60_qrtr_uim *q = ctx ? ctx->apdu.interface->userdata : NULL;
    if (!q || q->fd < 0 || !aid || aid_len == 0 || aid_len > 32)
        return -1;

    /* QMI_UIM_OPEN_LOGICAL_CHANNEL (0x0042):
     * TLV 0x01: Slot (uint8)
     * TLV 0x10: AID (uint8 len + aid[len]) */
    uint8_t tlvs[48];
    size_t o = 0;
    tlvs[o++] = 0x01; tlvs[o++] = 0x01; tlvs[o++] = 0x00; tlvs[o++] = q->slot;
    tlvs[o++] = 0x10; put_le16(tlvs + o, (uint16_t)(1u + aid_len)); o += 2;
    tlvs[o++] = aid_len;
    memcpy(tlvs + o, aid, aid_len);
    o += aid_len;

    uint8_t rx[1024];
    uint16_t qerr = 0;
    size_t resp_end = 0;
    ssize_t end = qmi_uim_call(q, QMI_UIM_OPEN_LOGICAL_CHANNEL, tlvs, o, rx, sizeof(rx), 10000, &qerr, &resp_end);
    if (end < 0) {
        uint8_t sw1 = 0, sw2 = 0;
        bool has_sw = (end == -2 && resp_end >= 7) && find_card_result_tlv(rx, resp_end, &sw1, &sw2);
        const char *tag = "CHANNEL_OPEN";
        if (end == -1) {
            tag = "APDU_IO";
        } else if (qerr == QMI_ERR_DEVICE_NOT_READY) {
            tag = "NO_SIM";
        } else if ((has_sw && is_aid_not_found_sw(sw1, sw2)) || qerr == QMI_ERR_SIM_FILE_NOT_FOUND) {
            tag = "AID_NOT_FOUND";
        }
        if (has_sw) {
            fprintf(stderr, "qmi_qrtr: [ERR:%s] open_logical_channel failed (qmi_err=0x%04x, sw=%02x%02x)\n",
                    tag, qerr, sw1, sw2);
        } else {
            fprintf(stderr, "qmi_qrtr: [ERR:%s] open_logical_channel failed (qmi_err=0x%04x)\n",
                    tag, qerr);
        }
        return -1;
    }

    bool have_ch = false;
    uint8_t ch = 0;
    uint8_t sw1 = 0, sw2 = 0;
    bool has_sw = find_card_result_tlv(rx, (size_t)end, &sw1, &sw2);

    size_t pos = 7;
    while (pos + 3 <= (size_t)end) {
        uint8_t  t = rx[pos];
        uint16_t l = get_le16(rx + pos + 1);
        pos += 3;
        if (pos + l > (size_t)end)
            break;
        if (t == 0x10 && l >= 1) {
            ch = rx[pos];
            have_ch = true;
            break;
        }
        pos += l;
    }

    if (!have_ch) {
        fprintf(stderr, "qmi_qrtr: [ERR:CHANNEL_OPEN] open_logical_channel missing channel_id TLV\n");
        return -1;
    }

    if (ch < 1 || ch > 19) {
        if (ch != 0)
            raw_close_channel(q, ch);
        fprintf(stderr, "qmi_qrtr: [ERR:CHANNEL_RANGE] logical channel %u outside allowed range 1..19\n", ch);
        return -1;
    }

    if (has_sw && sw1 != 0x90u && sw1 != 0x61u && sw1 != 0x62u && sw1 != 0x63u) {
        raw_close_channel(q, ch);
        const char *tag = is_aid_not_found_sw(sw1, sw2) ? "AID_NOT_FOUND" : "CHANNEL_OPEN";
        fprintf(stderr, "qmi_qrtr: [ERR:%s] open_logical_channel card rejected (sw=%02x%02x)\n",
                tag, sw1, sw2);
        return -1;
    }

    q->last_channel = (int)ch;
    return (int)ch;
}

static void apdu_interface_logic_channel_close(struct euicc_ctx *ctx, uint8_t channel)
{
    struct u60_qrtr_uim *q = ctx ? ctx->apdu.interface->userdata : NULL;
    if (!q)
        return;
    raw_close_channel(q, channel);
}

static int apdu_interface_transmit(struct euicc_ctx *ctx, uint8_t **rx_out, uint32_t *rx_len,
                                   const uint8_t *tx, uint32_t tx_len)
{
    struct u60_qrtr_uim *q = ctx ? ctx->apdu.interface->userdata : NULL;
    *rx_out = NULL;
    *rx_len = 0;
    if (!q || q->fd < 0 || q->last_channel < 1 || q->last_channel > 19 || !tx || tx_len == 0 || tx_len > 1500)
        return -1;

    /* QMI_UIM_SEND_APDU (0x003B):
     * TLV 0x01: Slot (uint8)
     * TLV 0x02: APDU (uint16 len_le + tx[tx_len])
     * TLV 0x10: Channel ID (uint8) */
    uint8_t tlvs[1536];
    size_t o = 0;
    tlvs[o++] = 0x01; tlvs[o++] = 0x01; tlvs[o++] = 0x00; tlvs[o++] = q->slot;
    tlvs[o++] = 0x02; put_le16(tlvs + o, (uint16_t)(2u + tx_len)); o += 2;
    put_le16(tlvs + o, (uint16_t)tx_len); o += 2;
    memcpy(tlvs + o, tx, tx_len);
    /* libeuicc sets CLA = (cla & 0xF0) | (ch & 0x0F), which is only valid for ISO7816 basic
     * channels 0..3. For extended logical channels 4..19, rewrite CLA per ISO/IEC 7816-4:
     * bit 7 preserved (0x80 proprietary / 0x00 interindustry), bit 6 set (0x40), bits 0..3 = ch-4. */
    if (q->last_channel >= 4 && q->last_channel <= 19) {
        uint8_t orig_cla = tlvs[o];
        tlvs[o] = (uint8_t)((orig_cla & 0x80u) | 0x40u | ((uint8_t)(q->last_channel - 4) & 0x0fu));
    }
    o += tx_len;
    tlvs[o++] = 0x10; tlvs[o++] = 0x01; tlvs[o++] = 0x00; tlvs[o++] = (uint8_t)q->last_channel;

    uint8_t rx[4096];
    uint16_t qerr = 0;
    ssize_t end = qmi_uim_call(q, QMI_UIM_SEND_APDU, tlvs, o, rx, sizeof(rx), 15000, &qerr, NULL);
    if (end < 0) {
        fprintf(stderr, "qmi_qrtr: [ERR:APDU_IO] send_apdu failed (qmi_err=0x%04x)\n", qerr);
        return -1;
    }

    size_t pos = 7;
    while (pos + 3 <= (size_t)end) {
        uint8_t  t = rx[pos];
        uint16_t l = get_le16(rx + pos + 1);
        pos += 3;
        if (pos + l > (size_t)end)
            break;
        if (t == 0x10 && l >= 2) {
            uint16_t alen = get_le16(rx + pos);
            if (2u + (size_t)alen > l) {
                fprintf(stderr, "qmi_qrtr: [ERR:APDU_IO] send_apdu malformed response length (%u > %u)\n",
                        (unsigned)alen, (unsigned)(l - 2u));
                return -1;
            }
            if (alen < 2u) {
                fprintf(stderr, "qmi_qrtr: [ERR:APDU_IO] send_apdu response too short (%u bytes)\n",
                        (unsigned)alen);
                return -1;
            }
            uint8_t *buf = malloc(alen);
            if (!buf)
                return -1;
            memcpy(buf, rx + pos + 2, alen);
            *rx_out = buf;
            *rx_len = alen;
            return 0;
        }
        pos += l;
    }
    fprintf(stderr, "qmi_qrtr: [ERR:APDU_IO] send_apdu missing response TLV\n");
    return -1;
}

static int libapduinterface_init(struct euicc_apdu_interface *ifstruct)
{
    set_deprecated_env_name(ENV_UIM_SLOT, "UIM_SLOT");
    int slot = getenv_or_default(ENV_UIM_SLOT, 1);
    if (slot < 1 || slot > 2) {
        fprintf(stderr, "qmi_qrtr: [ERR:NO_SIM] invalid %s=%d (must be 1 or 2)\n", ENV_UIM_SLOT, slot);
        return -1;
    }
    struct u60_qrtr_uim *q = calloc(1, sizeof(*q));
    if (!q)
        return -1;
    q->fd = -1;
    q->txn = 1;
    q->last_channel = -1;
    q->slot = (uint8_t)slot;

    memset(ifstruct, 0, sizeof(*ifstruct));
    ifstruct->connect             = apdu_interface_connect;
    ifstruct->disconnect          = apdu_interface_disconnect;
    ifstruct->logic_channel_open  = apdu_interface_logic_channel_open;
    ifstruct->logic_channel_close = apdu_interface_logic_channel_close;
    ifstruct->transmit            = apdu_interface_transmit;
    ifstruct->userdata            = q;
    return 0;
}

static int libapduinterface_main(int argc, char **argv)
{
    (void)argc;
    (void)argv;
    return 0;
}

static void libapduinterface_fini(struct euicc_apdu_interface *ifstruct)
{
    if (!ifstruct || !ifstruct->userdata)
        return;
    struct u60_qrtr_uim *q = ifstruct->userdata;
    if (q->last_channel > 0)
        raw_close_channel(q, (uint8_t)q->last_channel);
    if (q->fd >= 0)
        close(q->fd);
    free(q);
    ifstruct->userdata = NULL;
}

const struct euicc_driver driver_apdu_qmi_qrtr = {
    .type = DRIVER_APDU,
    .name = "qmi_qrtr",
    .init = (int (*)(void *))libapduinterface_init,
    .main = libapduinterface_main,
    .fini = (void (*)(void *))libapduinterface_fini,
};
