#include "orb_extractor.hpp"

#include <opencv2/core.hpp>
#include <opencv2/features2d.hpp>
#include <opencv2/imgcodecs.hpp>
#include <opencv2/imgproc.hpp>

#include <algorithm>
#include <cstring>

namespace numan::vision {

bool extract_orb_from_image_bytes(
    std::int64_t blob_id,
    const std::string& sha256_hex,
    const std::vector<std::uint8_t>& image_bytes,
    int max_keypoints,
    ORBFeatureBlob& out,
    std::string& err_out) {
    if (image_bytes.empty()) {
        err_out = "empty image buffer";
        return false;
    }
    cv::Mat decoded = cv::imdecode(image_bytes, cv::IMREAD_GRAYSCALE);
    if (decoded.empty()) {
        err_out = "cv::imdecode grayscale failed";
        return false;
    }

    const int nfeatures = std::clamp(max_keypoints, 100, 5000);
    auto orb = cv::ORB::create(nfeatures);

    std::vector<cv::KeyPoint> kps;
    cv::Mat descriptors;
    orb->detectAndCompute(decoded, cv::noArray(), kps, descriptors);

    out.blob_id = blob_id;
    out.sha256 = sha256_hex;
    out.keypoints.clear();

    if (descriptors.empty() || kps.empty()) {
        return true; // Valid image with low texture (0 keypoints)
    }
    if (descriptors.cols != 32 || descriptors.type() != CV_8U) {
        err_out = "unexpected ORB descriptor matrix layout";
        return false;
    }

    const int count = std::min<int>(static_cast<int>(kps.size()), descriptors.rows);
    out.keypoints.reserve(static_cast<std::size_t>(count));
    for (int i = 0; i < count; ++i) {
        ORBKeypointRecord rec{};
        rec.x = kps[static_cast<std::size_t>(i)].pt.x;
        rec.y = kps[static_cast<std::size_t>(i)].pt.y;
        rec.size = kps[static_cast<std::size_t>(i)].size;
        rec.angle = kps[static_cast<std::size_t>(i)].angle;
        rec.octave = kps[static_cast<std::size_t>(i)].octave;
        std::memcpy(rec.descriptor.data(), descriptors.ptr<std::uint8_t>(i), 32);
        out.keypoints.push_back(rec);
    }
    return true;
}

} // namespace numan::vision
