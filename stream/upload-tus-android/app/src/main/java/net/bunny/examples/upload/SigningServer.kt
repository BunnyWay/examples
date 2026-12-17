package net.bunny.examples.upload

import java.net.HttpURLConnection
import java.net.URL
import org.json.JSONObject

/** What the signing server returns for each upload. The API key never leaves the server. */
data class UploadCredentials(
    val videoId: String,
    val libraryId: String,
    val expirationTime: Long,
    val signature: String,
) {
    /** The four headers Bunny Stream checks on every TUS request. */
    val headers: Map<String, String>
        get() = mapOf(
            "AuthorizationSignature" to signature,
            "AuthorizationExpire" to expirationTime.toString(),
            "VideoId" to videoId,
            "LibraryId" to libraryId,
        )
}

data class VideoStatus(val status: Int, val encodeProgress: Int, val embedUrl: String) {
    val isFinished get() = status == 4
    val hasFailed get() = status == 5 || status == 6
}

/** Calls to server.mjs. These block, so call them off the main thread. */
object SigningServer {
    private val baseUrl = BuildConfig.SIGNING_SERVER_URL

    /**
     * Signs an upload. Pass the [videoId] of an unfinished upload to re-sign that same video.
     * The server only does that while the video is still waiting for its file, and creates a new
     * video otherwise, so compare the returned videoId before resuming.
     */
    fun credentials(title: String, videoId: String?): UploadCredentials {
        val body = JSONObject().put("title", title)
        if (videoId != null) body.put("videoId", videoId)
        val json = request("/api/uploads", body)

        return UploadCredentials(
            videoId = json.getString("videoId"),
            libraryId = json.getString("libraryId"),
            expirationTime = json.getLong("expirationTime"),
            signature = json.getString("signature"),
        )
    }

    fun status(videoId: String): VideoStatus {
        val json = request("/api/videos/$videoId")

        return VideoStatus(json.getInt("status"), json.getInt("encodeProgress"), json.getString("embedUrl"))
    }

    private fun request(path: String, body: JSONObject? = null): JSONObject {
        val connection = URL("$baseUrl$path").openConnection() as HttpURLConnection
        try {
            connection.connectTimeout = 10_000
            connection.readTimeout = 30_000
            if (body != null) {
                connection.requestMethod = "POST"
                connection.doOutput = true
                connection.setRequestProperty("Content-Type", "application/json")
                connection.outputStream.use { it.write(body.toString().toByteArray()) }
            }

            val ok = connection.responseCode == 200
            val text = (if (ok) connection.inputStream else connection.errorStream)
                ?.bufferedReader()?.use { it.readText() }
                .orEmpty()
            val json = runCatching { JSONObject(text) }.getOrDefault(JSONObject())
            if (!ok) error(json.optString("error", "The signing server returned ${connection.responseCode}"))

            return json
        } finally {
            connection.disconnect()
        }
    }
}
