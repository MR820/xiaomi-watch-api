import http from 'node:http'
import path from 'node:path'
import { fileURLToPath } from 'node:url'
import { LeaderboardStore } from './store.js'

const __dirname = path.dirname(fileURLToPath(import.meta.url))
const HOST = process.env.HOST || '127.0.0.1'
const PORT = Number(process.env.PORT) || 8787
const DATA_FILE =
  process.env.DATA_FILE || path.join(__dirname, 'data', 'leaderboard.json')

const store = new LeaderboardStore(DATA_FILE)

const HEALTH_BUF = Buffer.from('{"ok":true,"service":"saolei-leaderboard"}')
const NOT_FOUND_BUF = Buffer.from('{"ok":false,"code":"NOT_FOUND","message":"接口不存在"}')
const INVALID_JSON_BUF = Buffer.from('{"ok":false,"code":"INVALID_JSON","message":"JSON格式错误"}')

function sendBuf(res, status, buf) {
  res.writeHead(status, {
    'Content-Type': 'application/json; charset=utf-8',
    'Content-Length': buf.length
  })
  res.end(buf)
}

function sendJson(res, status, payload) {
  sendBuf(res, status, Buffer.from(JSON.stringify(payload)))
}

function parseQueryFast(rawQuery) {
  const out = {}
  if (!rawQuery) return out
  let start = 0
  while (start < rawQuery.length) {
    let amp = rawQuery.indexOf('&', start)
    if (amp === -1) amp = rawQuery.length
    const eq = rawQuery.indexOf('=', start)
    if (eq !== -1 && eq < amp) {
      const k = rawQuery.slice(start, eq)
      const v = rawQuery.slice(eq + 1, amp)
      out[k] = v.indexOf('%') !== -1 ? decodeURIComponent(v) : v
    }
    start = amp + 1
  }
  return out
}

function readJsonBody(req) {
  return new Promise((resolve, reject) => {
    const chunks = []
    let total = 0
    req.on('data', (chunk) => {
      total += chunk.length
      if (total > 32768) {
        reject(new Error('PAYLOAD_TOO_LARGE'))
        req.destroy()
        return
      }
      chunks.push(chunk)
    })
    req.on('end', () => {
      if (total === 0) return resolve({})
      try {
        resolve(JSON.parse(Buffer.concat(chunks, total).toString('utf8')))
      } catch (e) {
        reject(new Error('INVALID_JSON'))
      }
    })
    req.on('error', reject)
  })
}

export function createServer(customStore = store) {
  const server = http.createServer((req, res) => {
    const rawUrl = req.url || '/'
    const qIdx = rawUrl.indexOf('?')
    const pathname = qIdx === -1 ? rawUrl : rawUrl.slice(0, qIdx)

    if (req.method === 'GET') {
      if (pathname === '/api/leaderboard') {
        const qs = qIdx === -1 ? {} : parseQueryFast(rawUrl.slice(qIdx + 1))
        const buf = customStore.getLeaderboardBuffer({
          scope: qs.scope || 'total',
          deviceId: qs.deviceId || '',
          limit: qs.limit ? Number(qs.limit) : 30
        })
        return sendBuf(res, 200, buf)
      }

      if (pathname === '/api/health') {
        return sendBuf(res, 200, HEALTH_BUF)
      }

      if (pathname.startsWith('/api/player/')) {
        const rawId = pathname.slice(12)
        const deviceId = rawId.indexOf('%') !== -1 ? decodeURIComponent(rawId) : rawId
        const result = customStore.getPlayer(deviceId)
        return sendJson(res, 200, { ok: true, ...result })
      }

      return sendBuf(res, 404, NOT_FOUND_BUF)
    }

    if (req.method === 'POST') {
      readJsonBody(req)
        .then((body) => {
          if (pathname === '/api/score') {
            const result = customStore.submitScore(body)
            return sendJson(res, result.status, result)
          }
          if (pathname === '/api/player/nickname') {
            const result = customStore.setNickname(
              body.deviceId,
              body.nickname,
              body.deviceModel
            )
            return sendJson(res, result.status, result)
          }
          return sendBuf(res, 404, NOT_FOUND_BUF)
        })
        .catch((err) => {
          if (err.message === 'INVALID_JSON') {
            return sendBuf(res, 400, INVALID_JSON_BUF)
          }
          return sendJson(res, 500, {
            ok: false,
            code: err.message || 'INTERNAL_ERROR',
            message: '请求处理失败'
          })
        })
      return
    }

    return sendBuf(res, 404, NOT_FOUND_BUF)
  })

  server.keepAliveTimeout = 65000
  server.headersTimeout = 66000
  return server
}

if (process.argv[1] && path.resolve(process.argv[1]) === fileURLToPath(import.meta.url)) {
  const server = createServer()
  server.listen(PORT, HOST, () => {
    console.log(`[saolei-leaderboard] listening on ${HOST}:${PORT}`)
  })

  const shutdown = () => {
    store.flushSync()
    server.close(() => process.exit(0))
  }
  process.on('SIGINT', shutdown)
  process.on('SIGTERM', shutdown)
}
