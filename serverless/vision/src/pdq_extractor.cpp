#include "pdq_extractor.hpp"

#include <opencv2/core.hpp>
#include <opencv2/imgcodecs.hpp>
#include <opencv2/imgproc.hpp>

#ifdef NUMAN_WITH_META_PDQ
#include <hashing/pdqhashing.h>
#endif

#include <algorithm>
#include <array>
#include <cmath>
#include <iomanip>
#include <sstream>

namespace numan::vision {

namespace {

std::string bytes32_to_hex(const std::array<std::uint8_t, 32>& b) {
    std::ostringstream oss;
    oss << std::hex << std::setfill('0');
    for (auto v : b) {
        oss << std::setw(2) << static_cast<unsigned int>(v);
    }
    return oss.str();
}

} // namespace

bool compute_pdq_from_image_bytes(const std::vector<std::uint8_t>& image_bytes, PDQOutput& out, std::string& err_out) {
    if (image_bytes.empty()) {
        err_out = "empty image buffer";
        return false;
    }
    cv::Mat decoded = cv::imdecode(image_bytes, cv::IMREAD_COLOR);
    if (decoded.empty()) {
        err_out = "cv::imdecode failed";
        return false;
    }

    cv::Mat gray;
    cv::cvtColor(decoded, gray, cv::COLOR_BGR2GRAY);

#ifdef NUMAN_WITH_META_PDQ
    std::vector<float> buf1(static_cast<std::size_t>(gray.rows * gray.cols));
    std::vector<float> buf2(static_cast<std::size_t>(gray.rows * gray.cols));
    for (int r = 0; r < gray.rows; ++r) {
        const auto* row = gray.ptr<std::uint8_t>(r);
        for (int c = 0; c < gray.cols; ++c) {
            buf1[static_cast<std::size_t>(r * gray.cols + c)] = static_cast<float>(row[c]);
        }
    }
    facebook::pdq::hashing::Hash256 hash;
    int quality = 0;
    facebook::pdq::hashing::pdqHash256FromFloatLuma(
        buf1.data(), buf2.data(), gray.rows, gray.cols, gray.cols, 1, hash, quality);
    out.pdq_hash_hex = hash.format();
    out.quality = std::clamp(quality, 0, 100);
    out.algo_version = "meta-pdq-v1";
    return true;
#else
    // 64x64 luma -> 2D DCT -> top-left 16x16 AC coefficients median threshold (256-bit perceptual hash).
    cv::Mat resized;
    cv::resize(gray, resized, cv::Size(64, 64), 0, 0, cv::INTER_AREA);
    cv::Mat f32;
    resized.convertTo(f32, CV_32F);
    cv::Mat dct_mat;
    cv::dct(f32, dct_mat);

    std::array<float, 256> coeffs{};
    for (int r = 0; r < 16; ++r) {
        for (int c = 0; c < 16; ++c) {
            coeffs[static_cast<std::size_t>(r * 16 + c)] = dct_mat.at<float>(r + 1, c + 1);
        }
    }
    std::array<float, 256> sorted = coeffs;
    std::nth_element(sorted.begin(), sorted.begin() + 128, sorted.end());
    const float median = sorted[128];

    std::array<std::uint8_t, 32> digest{};
    for (int i = 0; i < 256; ++i) {
        if (coeffs[static_cast<std::size_t>(i)] > median) {
            digest[static_cast<std::size_t>(i / 8)] |= static_cast<std::uint8_t>(1u << (7 - (i % 8)));
        }
    }

    // Gradient energy heuristic for perceptual quality (0..100).
    cv::Mat gx, gy;
    cv::Sobel(resized, gx, CV_32F, 1, 0, 3);
    cv::Sobel(resized, gy, CV_32F, 0, 1, 3);
    const double grad_mean = cv::mean(cv::abs(gx) + cv::abs(gy))[0];
    out.pdq_hash_hex = bytes32_to_hex(digest);
    out.quality = std::clamp(static_cast<int>(grad_mean), 0, 100);
    out.algo_version = "pdq-dct-v1";
    return true;
#endif
}

} // namespace numan::vision
