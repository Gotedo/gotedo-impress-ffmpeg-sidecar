#ifndef DECODER_H
#define DECODER_H

#include <libavformat/avformat.h>
#include <libavcodec/avcodec.h>
#include <libswresample/swresample.h>
#include <libavutil/dict.h>
#include <libavutil/pixdesc.h>
#include <libavutil/time.h>
#include <libavutil/audio_fifo.h>
#include <libavutil/error.h>
#include <libavutil/opt.h>
#include <libavutil/channel_layout.h>
#include <libavutil/imgutils.h>
#include <libavutil/mathematics.h>
#include <libavutil/log.h>
#include <libavutil/hwcontext.h>
#include <libswscale/swscale.h>
#include <libavfilter/avfilter.h>
#include <libavfilter/buffersink.h>
#include <libavfilter/buffersrc.h>
#include <miniaudio.h>
#include <string.h>
#include <stdlib.h>
#include <stdio.h>
#include <stdbool.h>
#include <stdint.h>

#ifdef _WIN32
#include <windows.h>
#endif

#ifndef AV_PROFILE_UNKNOWN
#define AV_PROFILE_UNKNOWN -99
#endif

#ifndef AV_LEVEL_UNKNOWN
#define AV_LEVEL_UNKNOWN -99
#endif

// LOGGING SYSTEM
// Driven by compile-time tags. In Go/CGO, pass -DPRODUCTION
// via CGO_CFLAGS to disable development logs.
#ifndef PRODUCTION
#define LOG_DEBUG(prefix, fmt, ...)                         \
  do                                                        \
  {                                                         \
    printf("[%s] DEBUG: " fmt "\n", prefix, ##__VA_ARGS__); \
    fflush(stdout);                                         \
  } while (0)
#else
#define LOG_DEBUG(prefix, fmt, ...) /* Ignored in production */
#endif

#define LOG_INFO(prefix, fmt, ...)                         \
  do                                                       \
  {                                                        \
    printf("[%s] INFO: " fmt "\n", prefix, ##__VA_ARGS__); \
    fflush(stdout);                                        \
  } while (0)

#define LOG_WARN(prefix, fmt, ...)                         \
  do                                                       \
  {                                                        \
    printf("[%s] WARN: " fmt "\n", prefix, ##__VA_ARGS__); \
    fflush(stdout);                                        \
  } while (0)

#define LOG_ERROR(prefix, fmt, ...)                                  \
  do                                                                 \
  {                                                                  \
    fprintf(stderr, "[%s] ERROR: " fmt "\n", prefix, ##__VA_ARGS__); \
    fflush(stderr);                                                  \
  } while (0)

// Helper to format FFmpeg errors for logging
#define LOG_FFMPEG_ERR(prefix, msg, err_code)                          \
  do                                                                   \
  {                                                                    \
    char err_buf[AV_ERROR_MAX_STRING_SIZE] = {0};                      \
    av_make_error_string(err_buf, AV_ERROR_MAX_STRING_SIZE, err_code); \
    LOG_ERROR(prefix, "%s: %s (code: %d)", msg, err_buf, err_code);    \
  } while (0)

// Evaluates complex macros inside C space and assigns them to tokens CGO can read
enum
{
  // Native FFmpeg Error Codes
  GO_AVERROR_EOF = AVERROR_EOF,                   // End of file / stream
  GO_AVERROR_EAGAIN = AVERROR(EAGAIN),            // Resource temporarily unavailable (try again)
  GO_AVERROR_INVALIDDATA = AVERROR_INVALIDDATA,   // Invalid data found when processing input
  GO_AVERROR_BUG = AVERROR_BUG,                   // Internal bug detected
  GO_AVERROR_UNKNOWN = AVERROR_UNKNOWN,           // Unknown error (typically from external libraries)
  GO_AVERROR_EXIT = AVERROR_EXIT,                 // Immediate exit was requested by the application
  GO_AVERROR_PATCHWELCOME = AVERROR_PATCHWELCOME, // Feature not implemented yet, patches welcome

  // Component Discovery Errors
  GO_AVERROR_DECODER_NOT_FOUND = AVERROR_DECODER_NOT_FOUND,   // Decoder not found for the requested stream
  GO_AVERROR_ENCODER_NOT_FOUND = AVERROR_ENCODER_NOT_FOUND,   // Encoder not found for the requested codec
  GO_AVERROR_DEMUXER_NOT_FOUND = AVERROR_DEMUXER_NOT_FOUND,   // Demuxer not found for the input format
  GO_AVERROR_MUXER_NOT_FOUND = AVERROR_MUXER_NOT_FOUND,       // Muxer not found for the output format
  GO_AVERROR_PROTOCOL_NOT_FOUND = AVERROR_PROTOCOL_NOT_FOUND, // Protocol driver not found (e.g., rtsp, http)
  GO_AVERROR_FILTER_NOT_FOUND = AVERROR_FILTER_NOT_FOUND,     // Audio/Video filter not found
  GO_AVERROR_BSF_NOT_FOUND = AVERROR_BSF_NOT_FOUND,           // Bitstream filter not found

  // Buffer and Configuration Errors
  GO_AVERROR_BUFFER_TOO_SMALL = AVERROR_BUFFER_TOO_SMALL, // Provided data buffer size is too small
  GO_AVERROR_OPTION_NOT_FOUND = AVERROR_OPTION_NOT_FOUND, // Specified AVOption field was not found

  // Common POSIX-Wrapped I/O Errors
  GO_AVERROR_EIO = AVERROR(EIO),            // Generic Input/Output error
  GO_AVERROR_ENOMEM = AVERROR(ENOMEM),      // Cannot allocate memory / Out of memory
  GO_AVERROR_EINVAL = AVERROR(EINVAL),      // Invalid argument passed to function
  GO_AVERROR_ENOENT = AVERROR(ENOENT),      // No such file or directory found
  GO_AVERROR_ETIMEDOUT = AVERROR(ETIMEDOUT) // Connection or I/O operation timed out
};

typedef enum
{
  CONTAINER_FMP4 = 0,
  CONTAINER_WEBM = 1
} PassthroughContainerType;

typedef struct DemuxDecContext
{
  AVFormatContext *fmt_ctx;

  // Video Decoder State
  int video_stream_idx;
  AVCodecContext *video_dec_ctx;
  int is_passthrough;                      // 1 = Zero-Copy Remux, 0 = Transcode
  PassthroughContainerType container_type; // CONTAINER_FMP4 (0) or CONTAINER_WEBM (1)

  // Pixel format of the bound HW decoder surface (e.g. d3d11, videotoolbox).
  // AV_PIX_FMT_NONE when decoding in software or before a device is created.
  // Owned as a value only — no extra allocation or free is required.
  enum AVPixelFormat hw_pix_fmt;
  // Device backing hw_pix_fmt. This preserves decoder/encoder hardware
  // pairing (for example CUDA -> NVENC and D3D12VA -> h264_d3d12va).
  enum AVHWDeviceType hw_device_type;
  int hw_device_index; // explicit adapter index when the platform exposes one

  /* A verified preflight may supply this plan to StartStream. It is a hint,
   * never a lock: if the device changes, normal candidate fallback remains
   * available. Reusing it avoids repeating every failed adapter/backend trial
   * immediately after the UI has already run the same probe. */
  int preferred_hw_device_type;
  int preferred_hw_device_index;
  int preferred_encoder_width;
  int preferred_encoder_height;
  char preferred_encoder_name[64];

  // Audio Decoder State
  int audio_stream_idx;
  AVCodecContext *audio_dec_ctx;

  // Resampler State
  SwrContext *swr_ctx;

  // Target parameters
  int target_sample_rate;
  AVChannelLayout target_ch_layout;
  enum AVSampleFormat target_sample_fmt;

  // Robust Streaming Control States
  // These fields allow the background demux/remux goroutine to react to
  // pause, seek, and stop commands from the Go side in a thread-safe manner
  // without races on av_read_frame / av_seek_frame.
  // Decision: Use volatile + atomic operations for simple flags.
  // For seek_target we accept a small race window because seeking is infrequent.
  volatile int paused;              // 1 = user pause; pipeline should stop pushing new data
  volatile int backpressure_paused; // 1 = MSE runway too full; throttle remux
  volatile int64_t seek_target_ms;  // Target time when seek_requested is set
  volatile uint64_t seek_request_id; // Player correlation ID for seek diagnostics
  volatile int64_t seek_requested_at_us; // Monotonic request time for sidecar diagnostics
  volatile int seek_requested;      // Set to 1 by Go to request a seek
  volatile int stop_requested;      // Clean exit signal from Go
  volatile int eof_flushed;         // Indicates if EOF is reached and pipeline flushed; 1 = Flushed
} DemuxDecContext;

typedef struct TranscodeContext
{
  uintptr_t go_user_token;
  // Holds the current frame's PTS context dynamically
  double current_pts;
  void (*go_callback)(uint8_t *buf, int buf_size, uintptr_t user_token);
  // 1 = swallow muxer bytes (used to hide a rebuilt ftyp/moov after seek)
  volatile int suppress_output;
  // Drop the delayed ftyp/moov generated by a seek muxer while preserving its
  // absolute fragment timestamps and every subsequent media byte.
  volatile int suppress_seek_init_segment;
  int seek_init_box_index;
  int seek_init_box_kind;
  uint8_t seek_init_box_header[16];
  int seek_init_box_header_bytes;
  uint64_t seek_init_box_bytes_remaining;
  volatile int patch_seek_fragment_timestamps;
  uint8_t seek_fragment_header[16];
  int seek_fragment_header_bytes;
  uint64_t seek_fragment_box_bytes_remaining;
  uint8_t *seek_fragment_moof;
  uint64_t seek_fragment_moof_size;
  uint64_t seek_fragment_moof_bytes;
  volatile int capture_seek_fragment_origins;
  int64_t seek_fragment_decode_offsets[32];
  uint8_t seek_fragment_decode_offsets_valid[32];
} TranscodeContext;

typedef int (*VideoConversionProgressCallback)(double progress, const char *encoder_name,
                                              int hardware_accelerated, uintptr_t user_token);

// Struct mapping exactly to our proto/Go expectations
typedef struct
{
  char id[128];
  char name[256];
  bool is_default;
} NativeAudioDevice;

// Media properties schema
typedef struct
{
  // Container & Global Metadata
  char format_name[64];
  char format_long_name[128];
  int64_t duration_ms;
  int64_t file_size_bytes;
  int64_t bit_rate;

  char title[128];
  char author[128];
  char album[128];
  char track[16];
  char genre[64];
  char creation_time[64];
  char last_modified[64];

  // Primary Video Stream Parameters
  int32_t has_video;
  char video_codec[32];
  char video_codec_long_name[128];
  char video_profile[64];
  int32_t width;
  int32_t height;
  double framerate;
  char aspect_ratio[16];
  char pixel_format[32];
  char color_space[32];
  char color_transfer[32];
  char color_primaries[32];

  // Primary Audio Stream Parameters
  int32_t has_audio;
  char audio_codec[32];
  char audio_codec_long_name[128];
  char audio_profile[64];
  int32_t audio_channels;
  int32_t sample_rate;
  char channel_layout[64];
  int64_t audio_bit_rate;
  int64_t audio_packet_count;

  // Candidate Browser MIME Codec Strings
  char candidate_video_mime[128];
  char candidate_audio_mime[128];
  char candidate_full_mime[256];
} CMediaProperties;

// Runtime playback capability probe. This is intentionally separate from
// CMediaProperties: metadata can be valid while the host GPU/driver cannot
// sustain the required decode + encode path.
typedef struct
{
  int32_t native_gpu_supported;
  int32_t hardware_decode_supported;
  int32_t hardware_encode_supported;
  int32_t zero_copy_supported;
  int32_t cpu_fallback_available;
  int32_t encoder_frame_tested;
  int32_t decoder_device_type;
  int32_t decoder_frame_format;
  int32_t encoder_width;
  int32_t encoder_height;
  int32_t decoder_device_index;
  char decoder_backend[32];
  char encoder_backend[64];
  char failure_code[64];
  char reason[512];
} CPlaybackSupport;

// Function prototypes
int init_audio_resampler(DemuxDecContext *ctx);
int open_input_and_decoders(DemuxDecContext *ctx, const char *input_path);
void apply_playback_probe_plan(DemuxDecContext *ctx, const CPlaybackSupport *support);
void free_demux_dec_context(DemuxDecContext *ctx);

int init_fmp4_muxer(AVFormatContext **out_fmt_ctx, TranscodeContext *tx_ctx);
int write_fmp4_header(AVFormatContext *out_fmt_ctx);
void free_fmp4_muxer(AVFormatContext *out_fmt_ctx);

// Queries miniaudio context and populates devices buffer up to max_devices.
// Returns total number of devices found, or a negative error code.
int get_miniaudio_devices(NativeAudioDevice *devices, int max_devices);

// Probes a file and fills out the CMediaProperties memory layout
int probe_media_properties(const char *file_path, CMediaProperties *props,
                           int include_packet_counts);

// Opens the real decoder/encoder path, decodes a sample frame, and reports
// whether native GPU playback is actually available without starting a stream.
int probe_playback_support(const char *file_path, CPlaybackSupport *support);

// Extract a compressed image frame into a dynamically allocated buffer
int extract_video_screenshot(const char *file_path, int64_t time_ms, uint8_t **out_buf, int *out_size);

// Converts a source video to an H.264/AAC MP4 using the linked libav* APIs.
// cancel_flag is an atomic integer shared with the Go RPC handler. Returns 0
// on success or a negative AVERROR code; err_buf receives a readable detail.
int convert_video_file(const char *source_path, const char *output_path,
                       int video_bitrate_kbps, int audio_bitrate_kbps,
                       const char *encoder_preset, int preserve_hdr,
                       int allow_hardware_encoder,
                       int double_pass_requested, int max_output_resolution,
                       const char *passlog_prefix,
                       volatile int *cancel_flag,
                       VideoConversionProgressCallback progress_callback,
                       uintptr_t user_token, char *encoder_name,
                       size_t encoder_name_size, int *hardware_accelerated,
                       int *double_pass_used,
                       char *err_buf, size_t err_buf_size);
int conversion_pin_current_thread(int core_id, void **state_out);
void conversion_restore_thread_affinity(void *state);
void conversion_get_cpu_counts(int *logical_out, int *physical_out);
int conversion_compute_output_dimensions(int input_width, int input_height,
                                         int max_output_resolution,
                                         int *output_width, int *output_height);

// Rescales decoded presentation timestamps into encoder time and guarantees
// strictly increasing PTS for sources with duplicate frame timestamps.
int64_t conversion_rescale_monotonic_pts(int64_t input_pts,
                                         int input_time_base_num,
                                         int input_time_base_den,
                                         int output_time_base_num,
                                         int output_time_base_den,
                                         int64_t *last_output_pts);

// Shared HDR-to-SDR frame converter used by playback, screenshots, and file conversion.
int tone_map_hdr_frame(AVFilterGraph **graph, AVFilterContext **source,
                       AVFilterContext **sink, AVFrame *input, AVFrame *output,
                       AVRational time_base, int output_width, int output_height,
                       enum AVColorRange output_range, enum AVPixelFormat output_format,
                       uintptr_t go_token, int *reported_frame_processed);
int sidecar_go_conversion_progress(double progress, const char *encoder_name,
                                   int hardware_accelerated, uintptr_t user_token);
void request_video_conversion_cancel(volatile int *cancel_flag);

int run_production_mux_and_play(DemuxDecContext *dec_ctx, uintptr_t go_token);

// Control functions for runtime playback control

/**
 * ROBUST INCREMENTAL STREAMING PIPELINE
 *
 * This function implements a proper streaming model combining the best aspects
 * of paced remuxing, just-in-time audio, and controllable background processing.
 *
 * Key Design Decisions & Rationale:
 * - Uses PTS read-ahead window (Option 1) so we only remux video ~8-12 seconds
 *   ahead of what the browser is currently rendering. This prevents wasting
 *   CPU/disk on unwatched parts of long videos.
 * - Audio is decoded just-in-time (Option 2): before decoding an audio packet
 *   we check ring buffer free space. If low, we sleep. This naturally throttles
 *   the entire pipeline to roughly real-time speed.
 * - Control flags in DemuxDecContext (Option 3 style) allow clean pause/seek/stop
 *   while the loop is running. The loop checks these flags frequently.
 * - The goroutine stays alive until explicit stop or client disconnect.
 *   It does NOT exit on EOF while the client is still connected.
 * - Audio processing is stopped exactly when paused == 1. This guarantees
 *   A/V sync on resume (no audio "running ahead" while video is frozen).
 *
 * Merits:
 *   + Excellent CPU efficiency for long videos (only processes what is needed).
 *   + True incremental streaming behavior.
 *   + Pause exactly freezes both video delivery and audio decoding.
 *   + Seek works cleanly even while pipeline is active.
 *   + Backpressure via channel size + PTS window.
 *
 * Demerits / Trade-offs:
 *   - Slightly more complex than the original burst version.
 *   - Requires the frontend to regularly report current PTS via set_session_pts
 *     (already happening).
 *   - On very high bitrate video with tiny GOP, the read-ahead may still send
 *     a few MB quickly, but far less than the entire file.
 */
int run_streaming_mux_and_play(DemuxDecContext *dec_ctx, uintptr_t go_token);

// Control flag setters (called from Go to signal the streaming loop)
void set_dec_ctx_paused(DemuxDecContext *ctx, int paused);
void set_dec_ctx_backpressure_paused(DemuxDecContext *ctx, int paused);
void request_seek_on_dec_ctx(DemuxDecContext *ctx, int64_t seek_ms, uint64_t seek_id);
void request_stop_on_dec_ctx(DemuxDecContext *ctx);

// Media probe banner
void log_input_stream_properties(DemuxDecContext *ctx, const char *file_path);

// Forward declaration of the zero-copy passthrough loop
int run_passthrough_mux_loop(DemuxDecContext *dec_ctx, uintptr_t go_token, PassthroughContainerType container_type);

#endif // DECODER_H
