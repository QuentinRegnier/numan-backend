#include "ransac_verifier.hpp"

#include <opencv2/calib3d.hpp>
#include <opencv2/core.hpp>
#include <opencv2/features2d.hpp>

#include <algorithm>
#include <cmath>
#include <cstring>
#include <vector>

namespace numan::vision {

namespace {

cv::Mat to_descriptor_mat(const std::vector<ORBKeypointRecord>& kps) {
    cv::Mat m(static_cast<int>(kps.size()), 32, CV_8U);
    for (std::size_t i = 0; i < kps.size(); ++i) {
        std::memcpy(m.ptr<std::uint8_t>(static_cast<int>(i)), kps[i].descriptor.data(), 32);
    }
    return m;
}

bool is_well_conditioned_homography(const cv::Mat& H) {
    if (H.empty() || H.rows != 3 || H.cols != 3) return false;
    const double det = H.at<double>(0, 0) * H.at<double>(1, 1) - H.at<double>(0, 1) * H.at<double>(1, 0);
    if (!std::isfinite(det) || std::fabs(det) < 1e-3 || std::fabs(det) > 1e3) {
        return false;
    }
    const double sx = std::hypot(H.at<double>(0, 0), H.at<double>(1, 0));
    const double sy = std::hypot(H.at<double>(0, 1), H.at<double>(1, 1));
    if (sx < 0.05 || sx > 20.0 || sy < 0.05 || sy > 20.0) {
        return false;
    }
    const double p0 = std::fabs(H.at<double>(2, 0));
    const double p1 = std::fabs(H.at<double>(2, 1));
    return p0 < 0.01 && p1 < 0.01;
}

} // namespace

RANSACVerificationResult verify_geometric_ransac(
    const ORBFeatureBlob& query,
    const ORBFeatureBlob& candidate,
    double lowe_ratio,
    double ransac_reproj_threshold) {
    RANSACVerificationResult res{};
    if (query.keypoints.size() < 4 || candidate.keypoints.size() < 4) {
        return res;
    }

    const cv::Mat desc_q = to_descriptor_mat(query.keypoints);
    const cv::Mat desc_c = to_descriptor_mat(candidate.keypoints);

    cv::BFMatcher matcher(cv::NORM_HAMMING, false);
    std::vector<std::vector<cv::DMatch>> knn_matches;
    matcher.knnMatch(desc_q, desc_c, knn_matches, 2);

    std::vector<cv::Point2f> pts_q;
    std::vector<cv::Point2f> pts_c;
    pts_q.reserve(knn_matches.size());
    pts_c.reserve(knn_matches.size());

    for (const auto& pair : knn_matches) {
        if (pair.size() < 2) continue;
        if (pair[0].distance < lowe_ratio * pair[1].distance) {
            const auto& kq = query.keypoints[static_cast<std::size_t>(pair[0].queryIdx)];
            const auto& kc = candidate.keypoints[static_cast<std::size_t>(pair[0].trainIdx)];
            pts_q.emplace_back(kq.x, kq.y);
            pts_c.emplace_back(kc.x, kc.y);
        }
    }

    res.good_matches = static_cast<int>(pts_q.size());
    if (res.good_matches < 4) {
        return res;
    }

    cv::Mat inlier_mask;
    cv::Mat H = cv::findHomography(pts_q, pts_c, cv::RANSAC, ransac_reproj_threshold, inlier_mask, 2000, 0.995);
    if (H.empty() || inlier_mask.empty()) {
        return res;
    }

    int inliers = 0;
    for (int i = 0; i < inlier_mask.rows; ++i) {
        if (inlier_mask.at<std::uint8_t>(i, 0) != 0) {
            ++inliers;
        }
    }
    res.inliers = inliers;
    res.inlier_ratio = static_cast<double>(inliers) / static_cast<double>(res.good_matches);
    res.homography_valid = is_well_conditioned_homography(H) && inliers >= 8;
    // Composite geometric score in [0, 1] combining inlier ratio and saturated inlier count.
    const double count_factor = std::min(1.0, static_cast<double>(inliers) / 40.0);
    res.homography_score = res.homography_valid ? (0.5 * res.inlier_ratio + 0.5 * count_factor) : 0.0;
    return res;
}

} // namespace numan::vision
