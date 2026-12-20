# 0008. gated を置かないときは呼び手ごとの Bearer token を確かめる

- Date: 2026-12-20
- Status: Accepted

## Context

gated のあるクラスタが止まっても、別の環境で少数の呼び手が 1 つのサブスクリプションを使えるようにしたい。gated は要求ごとに署名したアサーションを発行する。Proxy を別の環境に移しても、gated が止まれば呼び手は新しいアサーションを得られない。

`serve` はアサーションの確認を明示的に切れるが、その場合は Proxy に届く者が誰でもサブスクリプションを使える。呼び手を個別に識別して利用を止めることもできない。

## Decision

### 1. 起動時に呼び手の確かめ方を一つ選ぶ

上流の種類を問わず、gated のアサーションを確かめるか、Proxy が呼び手の Bearer token を直接確かめるかを `serve` ごとに決める。両方を設定しても、どちらも設定しなくても起動しない。ADR-0004 の Decision 項 3（設定しなければ起動しない）で認めた明示的な確認の省略は、どちらの設定もない場合に限って残す。

gated を使うときはアサーションを必須とする。認証に失敗しても、別の方式で試し直さない。どちらの方式でも、死活確認を除き、パスとメソッドを調べる前に呼び手を確かめる。

### 2. 呼び手ごとに異なる token を配る

直接確かめる場合、配置の側が呼び手の名前ごとに別の token をファイルで Proxy に渡す。各呼び手には自分の token だけを渡す。Proxy は要求ごとにファイルを読み直し、`Authorization` の Bearer token と定数時間で照合する。該当する呼び手が一人に決まらないときや、一覧を読み取れないときは 401 で断る。前に読んだ値では通さない。

ログの主体には確かめた呼び手の名前だけを使う。token はログにもエラーにも書かない。上流には `Authorization` をサブスクリプションの access token に置き換えて送る。

### 本 ADR で決定しないこと

- 設定名とファイルの形式は README の「serve」で定める。
- 待ち受けの範囲と通信経路の保護は配置の責任とする。Kubernetes では Service と NetworkPolicy で到達できる範囲を絞る。配置の指針は README の「Running in Kubernetes」に記す。

## Consequences

gated がなくても、Proxy を再起動せずに一人分の token を交換、または失効させられる。代わりに、配置の側が token を配り、漏れたときには交換する。交換するまでは token を持つ者を本人と区別できない。要求のたびに全員分のファイルを読むため、呼び手が少ない配置に向く。

## Alternatives Considered

全員で一つの token を共有すると、誰が使ったかを記録できず、一人の利用を止めるために全員の token を交換することになる。

## Related ADRs

- Related: [ADR-0001 Responses API をそのまま通す Proxy にする](0001-pass-through-proxy.md) の Decision 項 1（変えるのは資格情報だけ）。上流への資格情報の付け替えを共用する。
- Related: [ADR-0004 gated のアサーションを確かめて、直接の到達を断る](0004-refusing-direct-access.md) の Decision 項 1（要求のたびにアサーションを確かめる）と項 3（設定しなければ起動しない）。gated を使う配置の決定は変えない。
- Related: [ADR-0005 鍵・token をログに出さず、アクセスログは決めた欄だけにする](0005-keeping-secrets-out-of-logs.md) の Decision 項 1（アクセスログに書くもの）。直接確かめた呼び手にも同じ欄を使う。

## References

- `cmd/llm-proxy/main.go` の `parseServe` と `serve`、`internal/proxy/proxy.go` の `handler.ServeHTTP` と `New`（a49eb0a、2026-12-20 確認）。アサーションの設定と省略、要求の検査順、上流へ送る資格情報。
