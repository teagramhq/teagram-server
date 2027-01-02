# source: github.com/telegramdesktop/tdesktop v7.5.3 (2ace1e894515be4cf8c9e9c69347346404effe42), layer 237
# Telegram/SourceFiles/api/api_read_metrics.cpp:115-150
# (a post read in its channel, outside the News feed: no recommendation)
body: { messages.reportReadMetrics
  peer: { inputPeerChannel channel_id: <N>, access_hash: <N> },
  metrics: [ { inputMessageReadMetric flags: 24
    msg_id: <N>,
    view_id: <N>,
    time_in_view_ms: <N>,
    active_time_in_view_ms: <N>,
    height_to_viewport_ratio_permille: <N>,
    seen_range_ratio_permille: <N>,
    surface: "channel",
    event_time: <N>,
  } ],
}
