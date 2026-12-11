package net.bunny.examples.upload

import android.app.Application
import android.net.Uri
import androidx.core.content.edit
import androidx.lifecycle.AndroidViewModel
import androidx.lifecycle.viewModelScope
import io.tus.android.client.TusAndroidUpload
import io.tus.android.client.TusPreferencesURLStore
import io.tus.java.client.TusClient
import io.tus.java.client.TusExecutor
import java.net.URL
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.launch

sealed interface UploadState {
    data object Idle : UploadState
    data object Preparing : UploadState
    data class Uploading(val progress: Float) : UploadState
    data class Encoding(val percent: Int) : UploadState
    data class Ready(val embedUrl: String) : UploadState
    data class Failed(val message: String) : UploadState
}

class UploadViewModel(application: Application) : AndroidViewModel(application) {
    private val _state = MutableStateFlow<UploadState>(UploadState.Idle)
    val state: StateFlow<UploadState> = _state

    // Upload URLs from tus-android-client, so an upload survives the app being killed.
    private val urlStore = TusPreferencesURLStore(application.getSharedPreferences("tus", 0))

    // The Bunny Stream video each upload is going into, keyed by the upload's fingerprint.
    private val videoIds = application.getSharedPreferences("video-ids", 0)

    fun upload(uri: Uri) {
        _state.value = UploadState.Preparing
        viewModelScope.launch(Dispatchers.IO) {
            try {
                val videoId = uploadFile(uri)
                waitForEncoding(videoId)
            } catch (e: Exception) {
                _state.value = UploadState.Failed(e.message ?: "Upload failed")
            }
        }
    }

    private fun uploadFile(uri: Uri): String {
        val context = getApplication<Application>()
        val upload = TusAndroidUpload(uri, context)
        val title = upload.metadata["filename"] ?: "Video"
        val fingerprint = upload.fingerprint

        // Only resume a stored upload URL with the video it was started for. Ask the server to
        // re-sign that video, and only resume if it did. Otherwise the server made a new video,
        // so start a new upload for it.
        val storedVideoId = videoIds.getString(fingerprint, null)
        val credentials = SigningServer.credentials(title, storedVideoId)
        if (credentials.videoId != storedVideoId) {
            urlStore.remove(fingerprint)
            videoIds.edit { putString(fingerprint, credentials.videoId) }
        }

        val client = TusClient().apply {
            uploadCreationURL = URL("https://video.bunnycdn.com/tusupload")
            enableResuming(urlStore)
            enableRemoveFingerprintOnSuccess()
            headers = credentials.headers
        }

        // Bunny Stream needs filetype and title, not the filename tus-android-client sets.
        upload.metadata = mapOf(
            "filetype" to (context.contentResolver.getType(uri) ?: "video/mp4"),
            "title" to title,
        )

        // TusExecutor catches network failures and calls makeAttempt again after a short delay.
        // resumeOrCreateUpload checks the URL store first, so each attempt carries on from the
        // last offset Bunny Stream acknowledged.
        val finished = object : TusExecutor() {
            override fun makeAttempt() {
                val uploader = client.resumeOrCreateUpload(upload)
                uploader.chunkSize = 1024 * 1024
                _state.value = UploadState.Uploading(uploader.offset.toFloat() / upload.size)
                while (uploader.uploadChunk() > -1) {
                    _state.value = UploadState.Uploading(uploader.offset.toFloat() / upload.size)
                }
                uploader.finish()
            }
        }.makeAttempts()
        if (!finished) error("The upload was interrupted. Pick the same video to resume it.")

        videoIds.edit { remove(fingerprint) }

        return credentials.videoId
    }

    private suspend fun waitForEncoding(videoId: String) {
        _state.value = UploadState.Encoding(0)
        while (true) {
            val video = runCatching { SigningServer.status(videoId) }.getOrNull()
            when {
                video == null -> Unit // Keep polling through a dropped connection.
                video.isFinished -> {
                    _state.value = UploadState.Ready(video.embedUrl)
                    return
                }
                video.hasFailed -> {
                    // Status 6 means storing the uploaded file failed, so it needs sending again.
                    _state.value = UploadState.Failed(
                        if (video.status == 6) "The upload failed on Bunny Stream's side. Please upload the file again."
                        else "Bunny Stream couldn't encode this video",
                    )
                    return
                }
                else -> _state.value = UploadState.Encoding(video.encodeProgress)
            }
            delay(3_000)
        }
    }
}
