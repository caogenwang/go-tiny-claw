#!/usr/bin/env python3
"""One-off MySQL connection diagnostic; does not modify database data.

Dependency: PyMySQL[rsa]. The rsa extra supports applicable SHA-2 authentication.
Defaults match the requested host, port and user. No password is stored here.
Enter it interactively, or supply MYSQL_PASSWORD using secure environment setup.

--tcp-only checks the port without dependencies or database authentication.
This diagnostic does not configure TLS; use only on an authorized, controlled
network. It is not the production database configuration or a backend migration.
"""

import argparse
import getpass
import os
import socket
import sys


DEFAULT_HOST = "10.138.27.128"
DEFAULT_PORT = 3306
DEFAULT_USER = "root"
QUERY = "SELECT VERSION() AS version, CURRENT_USER() AS login_user"


def positive_timeout(value):
    try:
        seconds = int(value)
    except ValueError:
        raise argparse.ArgumentTypeError("超时必须是 1–60 秒的整数") from None
    if not 1 <= seconds <= 60:
        raise argparse.ArgumentTypeError("超时必须是 1–60 秒的整数")
    return seconds


def load_password():
    password = os.environ.get("MYSQL_PASSWORD")
    if password:
        return password
    if not sys.stdin.isatty():
        raise ValueError(
            "没有交互终端或 MYSQL_PASSWORD；请在终端交互输入密码，"
            "不要把密码放在命令参数、源码或日志中"
        )
    password = getpass.getpass("MySQL 密码（输入不显示）：")
    if not password:
        raise ValueError("密码不能为空")
    return password


def check_tcp(args):
    try:
        with socket.create_connection((args.host, args.port), timeout=args.timeout):
            print(f"TCP 连接成功：{args.host}:{args.port}")
            print("仅确认端口可达，尚未验证 MySQL 协议、密码或账号权限。")
        return 0
    except OSError as exc:
        print(f"TCP 连接失败：{exc}", file=sys.stderr)
        return 1


def check_mysql(args):
    try:
        import pymysql
    except ImportError:
        print("缺少依赖：请在独立虚拟环境安装 PyMySQL[rsa]。", file=sys.stderr)
        return 2

    try:
        password = load_password()
    except (ValueError, EOFError) as exc:
        print(str(exc), file=sys.stderr)
        return 2

    connection = None
    try:
        connection = pymysql.connect(
            host=args.host,
            port=args.port,
            user=args.user,
            password=password,
            connect_timeout=args.timeout,
            read_timeout=args.timeout,
            write_timeout=args.timeout,
            charset="utf8mb4",
            autocommit=True,
        )
        with connection.cursor() as cursor:
            cursor.execute(QUERY)
            row = cursor.fetchone()
        if row is None or len(row) != 2:
            raise RuntimeError("服务器没有返回预期的版本与登录账号")
        print(f"MySQL 连接及认证成功：{args.host}:{args.port}")
        print(f"服务器版本：{row[0]}")
        print(f"登录账号：{row[1]}")
        print("仅查询版本和当前账号，未修改数据库；TLS 未配置。")
        return 0
    except Exception as exc:
        # Never print the password, even if an upstream exception contains it.
        message = str(exc).replace(password, "<redacted>")
        print(f"MySQL 检查失败：{message}", file=sys.stderr)
        return 1
    finally:
        if connection is not None:
            try:
                connection.close()
            except Exception:
                print("关闭数据库连接失败；诊断进程即将退出。", file=sys.stderr)


def main():
    parser = argparse.ArgumentParser(description="只读检查 MySQL 连接和登录")
    parser.add_argument("--host", default=DEFAULT_HOST)
    parser.add_argument("--port", type=int, default=DEFAULT_PORT)
    parser.add_argument("--user", default=DEFAULT_USER)
    parser.add_argument("--timeout", type=positive_timeout, default=5)
    parser.add_argument("--tcp-only", action="store_true", help="只检查 TCP，无需密码或依赖")
    args = parser.parse_args()
    if not 1 <= args.port <= 65535:
        parser.error("端口必须在 1–65535 范围内")
    return check_tcp(args) if args.tcp_only else check_mysql(args)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        print("\n检查已取消。", file=sys.stderr)
        sys.exit(130)
