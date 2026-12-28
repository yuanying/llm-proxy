# 0009. ChatGPT の利用枠は別のプロセスと別のログインで読む

- Date: 2026-12-28
- Status: Accepted

## Context

サブスクリプションを使う人は、次のリセットまでに週の枠をどれだけ使ったかを知りたい。推論の応答を調べたところ、利用枠の情報は付いていなかった。ChatGPT には利用枠を返す非公開の API があるが、推論用のログインで得た access token で読もうとすると 401 が返った。Codex が使うログインは、推論用の動的なクライアント登録とは別の公開クライアントを使う。

## Decision

### 1. 推論の経路に利用枠の取得を入れない

同じ binary の別のサブコマンドを別の Pod で動かす。推論の要求と応答には触れず、起動時とその後一定の間隔で ChatGPT の利用枠を読む。Prometheus からの要求には、専用の待ち受けでメモリにある結果を返す。要求をきっかけに上流へは接続しない。待ち受けには認証がないので、配置の側で監視元と死活確認に到達元を絞る。

### 2. 利用枠を読む Pod で Codex のログインを行う

人が端末に表示された URL を手元のブラウザで開き、表示された利用者用のコードを入力して許可する。Pod が認可の結果を取りに行くので、ブラウザから Pod への戻り先は要らない。許可を得られないときはファイルを変えない。

この token は読み取り専用ではなく、Codex の推論にも使える。推論用と同様に保護し、利用枠の取得と認可・更新の決まった宛先にだけ送る。リダイレクトは追わない。token、機械用の device code、認可の途中の値、上流の本文をログ・エラー・メトリクスに出さない。

専用のデータのディレクトリに置き、取り違えても上書きしないようにファイル名も分ける。利用枠用の印がない token は使わない。更新は排他ロックを持つ 1 プロセスに限り、ログインと更新の結果は atomic に保存する。ログイン前も待ち受けを開き、取得のたびにファイルの差し替えを確かめる。

### 3. 読めないときは古い値を消す

プラン全体の枠だけを長さで区別し、使用率と、分かればリセットの Unix 時刻を返す。モデル別の枠、アカウント、プラン、残高は出さない。成功のたびに全体を置き換え、なくなった枠を残さない。

取得の成否と最後の成功時刻は枠とは別に返す。非公開の API が変わって枠を一つも解釈できない場合も失敗とする。一時的な失敗を許しつつ、最後の成功から取得間隔の 3 倍（既定で 15 分）が経つか、枠のリセット時刻が来たら、その枠を出さない。取得に失敗しても死活確認には成功を返す。

401 なら一度だけ更新して再取得する。再び読めるまでは 401 を理由に更新を繰り返さない。429 では上流が指定する待ち時間を守る。失敗しても推論用の token では試さない。

### 本 ADR で決定しないこと

- 起動引数、操作手順、系列名は README の「ChatGPT usage」に記す。

## Consequences

非公開の API が止まったり変わったりしても、推論は続く。代わりに、推論に使える資格情報をもう一組と、そのための Pod と永続領域を管理する。認可方式や応答の変更には取得側で追従する必要がある。監視側は値がないことを使用率ゼロと区別し、取得の成否も監視する。

## Related ADRs

- Related: [ADR-0001 Responses API をそのまま通す Proxy にする](0001-pass-through-proxy.md) の Decision 項 1（変えるのは資格情報だけ）。推論の中継は変えない。
- Related: [ADR-0002 token を 1 つのファイルに持ち、1 つのプロセスが refresh する](0002-token-storage-and-refresh.md) の Decision 項 3（書き換えは atomic に）と項 4（書くのは 1 つのプロセスだけ）。別のファイルにも適用する。
- Related: [ADR-0003 ログインは同じ binary のサブコマンドで、token の置き場所で行う](0003-login-inside-the-pod.md) の Decision 項 1（`llm-proxy login` を Pod の中で動かす）。利用枠用には別の認可方式を使う。
- Related: [ADR-0005 鍵・token をログに出さず、アクセスログは決めた欄だけにする](0005-keeping-secrets-out-of-logs.md) の Decision 項 2（書かないもの）。メトリクスにも適用する。

## References

- `POST https://api.openai.com/v1/responses` の応答と、推論用のログインでの `GET https://chatgpt.com/backend-api/wham/usage` の応答（運用者による実測、2026-12-28 確認）。
- `internal/oauth/oauth.go` の `Client.AuthorizeURL` と `Client.Exchange`（9155ef4、2026-12-28 確認）。
- pi-ai（npm `@earendil-works/pi-ai`）の `dist/auth/oauth/openai-codex.js` の `loginOpenAICodexDeviceCode` と `refreshAccessToken`、`dist/api/openai-codex-responses.js` の `stream` と `buildBaseCodexHeaders`（2026-12-28 確認）。
