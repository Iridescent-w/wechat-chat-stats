#!/usr/bin/env python
# -*- coding: utf-8 -*-
"""Read-only local WeChat 4.x database export for the Go application."""

import argparse
import hashlib
import json
import os
import re
import sys
import tempfile
import time

program_dir = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
runtime_site = os.path.join(program_dir, "runtime", "Lib", "site-packages")
if os.path.isdir(runtime_site):
    sys.path.insert(0, runtime_site)

dbm = None


def configure_private_workdir(path):
    root = os.path.abspath(path)
    os.makedirs(root, exist_ok=True)
    os.environ["TMP"] = root
    os.environ["TEMP"] = root
    os.environ["WECHATAUTO_KEYS_DIR"] = os.path.join(root, "keys")
    tempfile.tempdir = root
    return root


def progress(message):
    print("[PROGRESS] " + message, file=sys.stderr, flush=True)


def fail(message):
    print("[ERROR] " + message, file=sys.stderr, flush=True)


def build_shard_maps(conn):
    conversations = {}
    senders = {}
    try:
        for rowid, username in conn.execute("SELECT rowid, user_name FROM Name2Id"):
            if not username:
                continue
            username = str(username)
            senders[int(rowid)] = username
            table = "Msg_" + hashlib.md5(username.encode("utf-8")).hexdigest()
            conversations[table] = username
    except Exception as exc:
        raise RuntimeError("消息分片缺少可用的 Name2Id 映射") from exc
    return conversations, senders


def sender_direction(sender_id, sender_map, own_wxid):
    if sender_id is None or not own_wxid:
        return None
    try:
        username = sender_map.get(int(sender_id), "")
    except (TypeError, ValueError):
        return None
    if not username:
        return None
    return username == own_wxid


def friendly_content(content, compressed, message_type):
    placeholder = "[%s]" % message_type
    if isinstance(content, bytes):
        content = dbm.WeChatDB._friendly_content(content, message_type)
    if content is None or not str(content).strip():
        content = placeholder
    if content == placeholder and isinstance(compressed, bytes) and compressed:
        decoded = dbm.WeChatDB._friendly_content(compressed, message_type)
        if decoded and decoded != placeholder:
            content = decoded
    return str(content).strip()


def stream_export(db, output):
    message_dbs = db._message_dbs()
    if not message_dbs:
        raise RuntimeError("没有找到微信消息分片")
    unkeyed = set(getattr(db, "unkeyed", []) or [])
    missing = [rel for rel in message_dbs if rel in unkeyed]
    if missing:
        raise RuntimeError("部分微信消息分片没有可用密钥")

    own_wxid = ""
    try:
        own_wxid = str(db.get_self_info().get("username") or "")
    except Exception:
        pass
    if not own_wxid:
        own_wxid = str(db.wxid or "")

    try:
        nicknames = db.nickname_map(refresh=True)
    except Exception:
        nicknames = {}

    total = 0
    unknown_senders = 0
    missing_timestamps = 0
    progress("stage=export")
    for index, rel in enumerate(message_dbs, 1):
        conn = None
        try:
            conn = db._open(rel)
            conversation_map, sender_map = build_shard_maps(conn)
            tables = [
                row[0] for row in conn.execute(
                    "SELECT name FROM sqlite_master WHERE type='table' AND name LIKE 'Msg_%'"
                )
                if re.fullmatch(r"Msg_[0-9a-fA-F]{32}", row[0] or "")
            ]
            for table in tables:
                username = conversation_map.get(table)
                if not username:
                    continue
                columns = {
                    row[1].lower()
                    for row in conn.execute("PRAGMA table_info(\"%s\")" % table)
                }
                required = {"real_sender_id", "create_time", "local_type", "message_content"}
                if not required.issubset(columns):
                    raise RuntimeError("微信消息表结构与读取器版本不匹配")
                compressed_col = "compress_content" if "compress_content" in columns else "NULL"
                query = (
                    "SELECT real_sender_id, create_time, local_type, message_content, "
                    "%s FROM \"%s\"" % (compressed_col, table)
                )
                cursor = conn.execute(query)
                name = str(nicknames.get(username) or username)
                while True:
                    rows = cursor.fetchmany(2000)
                    if not rows:
                        break
                    for sender_id, create_time, local_type, raw_content, compressed in rows:
                        try:
                            timestamp = int(create_time or 0)
                        except (TypeError, ValueError):
                            timestamp = 0
                        if timestamp >= 1_000_000_000_000:
                            timestamp //= 1000
                        if timestamp <= 0:
                            missing_timestamps += 1

                        try:
                            raw_type = int(local_type or 0)
                        except (TypeError, ValueError):
                            raw_type = 0
                        message_type = dbm.WeChatDB._msg_type_name(raw_type)
                        if not isinstance(message_type, str):
                            message_type = "类型 %s" % message_type
                        direction = sender_direction(sender_id, sender_map, own_wxid)
                        if direction is None:
                            unknown_senders += 1
                        content = friendly_content(raw_content, compressed, message_type)
                        record = {
                            "name": name,
                            "user": username,
                            "is_self": direction,
                            "ts": timestamp,
                            "type": message_type,
                            "content": content or "[%s]" % message_type,
                        }
                        output.write(json.dumps(record, ensure_ascii=False, separators=(",", ":")))
                        output.write("\n")
                        total += 1
                        if total % 20000 == 0:
                            output.flush()
                            progress("stage=rows count=%d" % total)
        except Exception as exc:
            raise RuntimeError("读取微信消息分片失败 (%s)" % type(exc).__name__) from exc
        finally:
            if conn is not None:
                try:
                    conn.close()
                except Exception:
                    pass
        progress("stage=shard current=%d total=%d" % (index, len(message_dbs)))

    output.flush()
    progress(
        "stage=summary unknown_senders=%d missing_timestamps=%d" %
        (unknown_senders, missing_timestamps)
    )
    return total


def main():
    global dbm
    parser = argparse.ArgumentParser()
    parser.add_argument("--db-dir", default=None)
    parser.add_argument("--out", required=True)
    parser.add_argument("--work-dir", required=True)
    args = parser.parse_args()
    args.work_dir = configure_private_workdir(args.work_dir)
    os.makedirs(os.path.dirname(os.path.abspath(args.out)), exist_ok=True)

    try:
        from wechatauto import db as dbm
    except Exception:
        fail("便携读取组件加载失败，请重新解压完整程序包。")
        return 2

    try:
        progress("stage=locate")
        db = dbm.WeChatDB(
            db_dir=args.db_dir,
            workdir=args.work_dir,
            keys_file=os.path.join(args.work_dir, "keys.json"),
        )
    except Exception as exc:
        text = str(exc).lower()
        if "未检测到 weixin.exe" in text or "please log in" in text:
            fail("未检测到已登录的微信桌面版，请先打开微信并登录。")
        elif "未找到微信数据库目录" in text or "未找到任何已登录账号" in text:
            fail(
                "没有定位到本机微信数据库目录，这不一定表示微信未登录。"
                "请确认使用 Windows 微信 4.x 且聊天记录已保存在本机；"
                "如果仍在使用 V4.0.0，请更新到 V4.0.1（已修复数据位置设为 D:\\ 等盘符根目录时的定位问题）。"
            )
        else:
            fail("无法初始化微信数据库读取。请确认微信已登录、程序与微信权限一致。")
        return 2

    message_dbs = db._message_dbs()
    if not message_dbs:
        fail("没有找到微信消息分片，请确认本机账号目录可访问。")
        return 3
    progress("stage=keys status=ok keys=%d" % len(getattr(db, "_keys", {})))
    progress("stage=sender_index")
    progress("stage=nickname")
    try:
        with open(args.out, "w", encoding="utf-8", buffering=1024 * 1024) as output:
            total = stream_export(db, output)
    except Exception as exc:
        fail(str(exc) if isinstance(exc, RuntimeError) else "导出消息失败，请确认数据库仍可读取。")
        return 4
    print("[DONE] total=%d" % total, file=sys.stderr, flush=True)
    return 0


if __name__ == "__main__":
    sys.exit(main())
