package net.bunny.examples.upload

import android.annotation.SuppressLint
import android.os.Bundle
import android.view.ViewGroup.LayoutParams
import android.view.ViewGroup.LayoutParams.MATCH_PARENT
import android.webkit.WebView
import android.webkit.WebViewClient
import androidx.activity.ComponentActivity
import androidx.activity.compose.rememberLauncherForActivityResult
import androidx.activity.compose.setContent
import androidx.activity.enableEdgeToEdge
import androidx.activity.result.PickVisualMediaRequest
import androidx.activity.result.contract.ActivityResultContracts.PickVisualMedia
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.aspectRatio
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.material3.Button
import androidx.compose.material3.LinearProgressIndicator
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Surface
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.unit.dp
import androidx.compose.ui.viewinterop.AndroidView
import androidx.lifecycle.viewmodel.compose.viewModel

class MainActivity : ComponentActivity() {
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        enableEdgeToEdge()
        setContent {
            MaterialTheme {
                Surface(Modifier.fillMaxSize()) {
                    UploadScreen()
                }
            }
        }
    }
}

@Composable
fun UploadScreen(viewModel: UploadViewModel = viewModel()) {
    val state by viewModel.state.collectAsState()
    val pickVideo = rememberLauncherForActivityResult(PickVisualMedia()) { uri ->
        if (uri != null) viewModel.upload(uri)
    }
    val busy = state is UploadState.Preparing || state is UploadState.Uploading || state is UploadState.Encoding

    Column(
        modifier = Modifier.safeDrawingPadding().padding(24.dp),
        verticalArrangement = Arrangement.spacedBy(24.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
    ) {
        Text("Bunny Stream", style = MaterialTheme.typography.headlineLarge, modifier = Modifier.fillMaxWidth())

        when (val current = state) {
            UploadState.Idle -> Text("Pick a video to upload it straight to Bunny Stream.")
            UploadState.Preparing -> Text("Getting a signed upload…")
            is UploadState.Uploading -> Progress("Uploading", current.progress)
            is UploadState.Encoding -> Progress("Uploaded. Bunny Stream is encoding it", current.percent / 100f)
            is UploadState.Ready -> Player(current.embedUrl)
            is UploadState.Failed -> Text(current.message, color = MaterialTheme.colorScheme.error)
        }

        Button(
            onClick = { pickVideo.launch(PickVisualMediaRequest(PickVisualMedia.VideoOnly)) },
            enabled = !busy,
        ) {
            Text("Choose a video")
        }
    }
}

@Composable
private fun Progress(label: String, fraction: Float) {
    Column(verticalArrangement = Arrangement.spacedBy(8.dp)) {
        Text("$label · ${(fraction * 100).toInt()}%")
        LinearProgressIndicator(progress = { fraction }, modifier = Modifier.fillMaxWidth())
    }
}

/** Bunny Player, loaded from the video's embed URL. */
@SuppressLint("SetJavaScriptEnabled")
@Composable
private fun Player(embedUrl: String) {
    AndroidView(
        factory = { context ->
            WebView(context).apply {
                // The player sizes itself with viewport units, which WebView resolves to 0
                // under the WRAP_CONTENT layout params AndroidView gives a view by default.
                layoutParams = LayoutParams(MATCH_PARENT, MATCH_PARENT)
                webViewClient = WebViewClient()
                settings.javaScriptEnabled = true
                settings.domStorageEnabled = true
                loadUrl(embedUrl)
            }
        },
        modifier = Modifier.fillMaxWidth().aspectRatio(16f / 9f),
    )
}
