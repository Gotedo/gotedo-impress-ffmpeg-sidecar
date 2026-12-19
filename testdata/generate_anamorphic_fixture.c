#include <libavcodec/avcodec.h>
#include <libavformat/avformat.h>
#include <libavutil/opt.h>
#include <libavutil/frame.h>
#include <stdio.h>
#include <stdlib.h>

/* Mux all encoded packets currently available from the fixture encoder. */
static int mux_available_packets(AVCodecContext *encoder, AVFormatContext *format,
                                 AVStream *stream, AVPacket *packet)
{
  int result = 0;
  while (result >= 0)
  {
    result = avcodec_receive_packet(encoder, packet);
    if (result == AVERROR(EAGAIN) || result == AVERROR_EOF)
    {
      return 0;
    }
    if (result < 0)
    {
      return result;
    }

    av_packet_rescale_ts(packet, encoder->time_base, stream->time_base);
    packet->stream_index = stream->index;
    result = av_interleaved_write_frame(format, packet);
    av_packet_unref(packet);
    if (result < 0)
    {
      return result;
    }
  }
  return result;
}

/* Generate the checked-in SAR 32:27 fixture using the linked FFmpeg C APIs. */
int main(int argc, char **argv)
{
  if (argc != 2)
  {
    fprintf(stderr, "usage: %s OUTPUT.mp4\n", argv[0]);
    return 2;
  }

  const int width = 720;
  const int height = 480;
  AVFormatContext *format = NULL;
  AVCodecContext *encoder = NULL;
  AVFrame *frame = NULL;
  AVPacket *packet = NULL;
  int result = 1;

  if (avformat_alloc_output_context2(&format, NULL, "mp4", argv[1]) < 0 || !format)
  {
    fprintf(stderr, "could not create MP4 output context\n");
    goto cleanup;
  }

  const AVCodec *codec = avcodec_find_encoder_by_name("libx264");
  if (!codec)
  {
    fprintf(stderr, "sidecar FFmpeg libraries do not include the libx264 encoder\n");
    goto cleanup;
  }

  AVStream *stream = avformat_new_stream(format, NULL);
  encoder = avcodec_alloc_context3(codec);
  if (!stream || !encoder)
  {
    fprintf(stderr, "could not allocate fixture stream and encoder\n");
    goto cleanup;
  }

  encoder->codec_id = AV_CODEC_ID_H264;
  encoder->codec_type = AVMEDIA_TYPE_VIDEO;
  encoder->width = width;
  encoder->height = height;
  encoder->pix_fmt = AV_PIX_FMT_YUV420P;
  encoder->time_base = (AVRational){1, 10};
  encoder->framerate = (AVRational){10, 1};
  encoder->sample_aspect_ratio = (AVRational){32, 27};
  encoder->bit_rate = 300000;
  encoder->gop_size = 10;
  encoder->max_b_frames = 0;
  if (format->oformat->flags & AVFMT_GLOBALHEADER)
  {
    encoder->flags |= AV_CODEC_FLAG_GLOBAL_HEADER;
  }
  av_opt_set(encoder->priv_data, "preset", "ultrafast", 0);
  av_opt_set(encoder->priv_data, "tune", "zerolatency", 0);

  if (avcodec_open2(encoder, codec, NULL) < 0 ||
      avcodec_parameters_from_context(stream->codecpar, encoder) < 0)
  {
    fprintf(stderr, "could not initialize fixture H.264 encoder\n");
    goto cleanup;
  }
  stream->time_base = encoder->time_base;
  stream->avg_frame_rate = encoder->framerate;
  stream->sample_aspect_ratio = encoder->sample_aspect_ratio;

  if (!(format->oformat->flags & AVFMT_NOFILE) && avio_open(&format->pb, argv[1], AVIO_FLAG_WRITE) < 0)
  {
    fprintf(stderr, "could not open fixture output\n");
    goto cleanup;
  }
  if (avformat_write_header(format, NULL) < 0)
  {
    fprintf(stderr, "could not write fixture header\n");
    goto cleanup;
  }

  frame = av_frame_alloc();
  packet = av_packet_alloc();
  if (!frame || !packet)
  {
    fprintf(stderr, "could not allocate fixture frame and packet\n");
    goto cleanup;
  }
  frame->format = encoder->pix_fmt;
  frame->width = width;
  frame->height = height;
  frame->sample_aspect_ratio = encoder->sample_aspect_ratio;
  if (av_frame_get_buffer(frame, 32) < 0)
  {
    fprintf(stderr, "could not allocate fixture frame buffer\n");
    goto cleanup;
  }

  for (int index = 0; index < 40; index++)
  {
    if (av_frame_make_writable(frame) < 0)
    {
      goto cleanup;
    }
    for (int y = 0; y < height; y++)
    {
      for (int x = 0; x < width; x++)
      {
        frame->data[0][y * frame->linesize[0] + x] = (uint8_t)((x + y + index * 3) & 0xff);
      }
    }
    for (int plane = 1; plane <= 2; plane++)
    {
      for (int y = 0; y < height / 2; y++)
      {
        for (int x = 0; x < width / 2; x++)
        {
          frame->data[plane][y * frame->linesize[plane] + x] = 128;
        }
      }
    }
    frame->pts = index;
    if (avcodec_send_frame(encoder, frame) < 0 ||
        mux_available_packets(encoder, format, stream, packet) < 0)
    {
      fprintf(stderr, "could not encode fixture frame %d\n", index);
      goto cleanup;
    }
  }

  if (avcodec_send_frame(encoder, NULL) < 0 ||
      mux_available_packets(encoder, format, stream, packet) < 0 ||
      av_write_trailer(format) < 0)
  {
    fprintf(stderr, "could not finalize fixture video\n");
    goto cleanup;
  }
  result = 0;

cleanup:
  av_packet_free(&packet);
  av_frame_free(&frame);
  avcodec_free_context(&encoder);
  if (format && !(format->oformat->flags & AVFMT_NOFILE))
  {
    avio_closep(&format->pb);
  }
  avformat_free_context(format);
  return result;
}
